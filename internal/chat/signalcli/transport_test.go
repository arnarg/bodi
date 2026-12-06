package signalcli

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/arnarg/bodi/internal/chat"
)

const (
	botNumber = "+3540000000"
	botUUID   = "bot-uuid"
	groupID   = "R1JPVVA="
)

// TestMain doubles as a fake signal-cli: when BODI_FAKE_SIGNAL_CLI is set,
// the test binary speaks JSON-RPC on stdio instead of running tests.
func TestMain(m *testing.M) {
	if os.Getenv("BODI_FAKE_SIGNAL_CLI") != "" {
		fakeSignalCLI()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// fakeSignalCLI emits the notifications in BODI_FAKE_EVENTS (one JSON
// envelope event per line) after its first request, answers requests, and
// exits after BODI_FAKE_EXIT_AFTER requests (0 = never). Every request is
// appended to BODI_FAKE_LOG.
func fakeSignalCLI() {
	exitAfter := 0
	fmt.Sscan(os.Getenv("BODI_FAKE_EXIT_AFTER"), &exitAfter)
	var events []string
	if f := os.Getenv("BODI_FAKE_EVENTS"); f != "" {
		raw, _ := os.ReadFile(f)
		for _, l := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
			if l != "" {
				events = append(events, l)
			}
		}
	}
	logf, _ := os.OpenFile(os.Getenv("BODI_FAKE_LOG"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	defer logf.Close()
	fmt.Fprintf(logf, "argv %s\n", strings.Join(os.Args[1:], " "))
	out := bufio.NewWriter(os.Stdout)
	sc := bufio.NewScanner(os.Stdin)
	n := 0
	for sc.Scan() {
		var req struct {
			ID     int64           `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(sc.Bytes(), &req) != nil {
			continue
		}
		fmt.Fprintf(logf, "%s %s\n", req.Method, req.Params)
		n++
		switch req.Method {
		case "getUserStatus":
			fmt.Fprintf(out, `{"jsonrpc":"2.0","id":%d,"result":[{"number":%q,"uuid":%q,"isRegistered":true}]}`+"\n", req.ID, botNumber, botUUID)
		case "send":
			fmt.Fprintf(out, `{"jsonrpc":"2.0","id":%d,"result":{"timestamp":555}}`+"\n", req.ID)
		case "getAttachment":
			fmt.Fprintf(out, `{"jsonrpc":"2.0","id":%d,"result":{"data":"aW1n"}}`+"\n", req.ID)
		case "sendTyping":
			fmt.Fprintf(out, `{"jsonrpc":"2.0","id":%d,"error":{"code":-1,"message":"nope"}}`+"\n", req.ID)
		default:
			fmt.Fprintf(out, `{"jsonrpc":"2.0","id":%d,"result":{}}`+"\n", req.ID)
		}
		if n == 1 {
			for _, e := range events {
				fmt.Fprintf(out, `{"jsonrpc":"2.0","method":"receive","params":%s}`+"\n", e)
			}
		}
		out.Flush()
		if exitAfter > 0 && n >= exitAfter {
			return
		}
	}
}

type fake struct {
	t   *testing.T
	log string
}

func newFake(t *testing.T, events []string, exitAfter int) (*fake, Options) {
	dir := t.TempDir()
	evFile := dir + "/events"
	if err := os.WriteFile(evFile, []byte(strings.Join(events, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	f := &fake{t: t, log: dir + "/log"}
	t.Setenv("BODI_FAKE_SIGNAL_CLI", "1")
	t.Setenv("BODI_FAKE_EVENTS", evFile)
	t.Setenv("BODI_FAKE_LOG", f.log)
	t.Setenv("BODI_FAKE_EXIT_AFTER", fmt.Sprint(exitAfter))
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return f, Options{Command: []string{exe, "--config", dir}, Account: botNumber, BotName: "bodi"}
}

func (f *fake) lines() []string {
	raw, _ := os.ReadFile(f.log)
	return strings.Split(strings.TrimSpace(string(raw)), "\n")
}

func groupMsg(ts int64, from, text, extra string) string {
	return fmt.Sprintf(`{"account":%q,"envelope":{"sourceNumber":null,"sourceUuid":%q,"sourceName":"Arnar","sourceDevice":1,"timestamp":%d,"dataMessage":{"timestamp":%d,"message":%q,"groupInfo":{"groupId":%q,"groupName":"Matur","revision":3,"type":"DELIVER"}%s}}}`,
		botNumber, from, ts, ts, text, groupID, extra)
}

func collect(t *testing.T, tr *Transport, want int) []chat.Message {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var mu sync.Mutex
	var got []chat.Message
	err := tr.Receive(ctx, func(_ context.Context, m chat.Message) error {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, m)
		if len(got) == want {
			cancel()
		}
		return nil
	})
	if err != context.Canceled {
		t.Fatalf("Receive = %v (got %d messages)", err, len(got))
	}
	return got
}

func TestReceiveConverts(t *testing.T) {
	f, opts := newFake(t, []string{
		groupMsg(1, "u-arnar", "hello", ""),
		// mention of the bot after an astral-plane emoji (UTF-16 offsets)
		groupMsg(3, "u-arnar", "🍕 ￼ how many recipes?", `,"mentions":[{"name":"+3540000000","number":"+3540000000","uuid":"bot-uuid","start":3,"length":1}]`),
		groupMsg(4, "u-arnar", "", `,"reaction":{"emoji":"👍","targetAuthorUuid":"bot-uuid","targetSentTimestamp":555,"isRemove":false}`),
		groupMsg(5, "u-arnar", "yes", `,"quote":{"id":555,"authorUuid":"bot-uuid","text":"ok?"}`),
		`{"account":"+3540000000","envelope":{"sourceUuid":"u-arnar","timestamp":6,"receiptMessage":{"when":6,"isDelivery":true,"timestamps":[555]}}}`,
		`{"account":"+3540000000","envelope":{"sourceNumber":"+3541111111","sourceUuid":"u-ally","sourceName":"Ally","timestamp":7,"dataMessage":{"timestamp":7,"message":"hi bot"}}}`,
		`{"account":"+3540000000","envelope":{"sourceUuid":"u-arnar","timestamp":8,"receiptMessage":{"when":8,"isRead":true,"timestamps":[555,556]}}}`,
	}, 0)
	tr := New(opts)
	got := collect(t, tr, 6)
	if got[0].Text != "hello" || got[0].Conversation.ID != "group:"+groupID || got[0].Conversation.Title != "Matur" || got[0].Addressed {
		t.Errorf("plain group message = %+v", got[0])
	}
	if got[1].Text != "🍕 @bodi how many recipes?" || !got[1].Addressed {
		t.Errorf("mention = %q addressed=%v", got[1].Text, got[1].Addressed)
	}
	if r := got[2].Reaction; r == nil || r.Emoji != "👍" || r.Target != (chat.MessageRef{AuthorID: botUUID, Timestamp: 555}) {
		t.Errorf("reaction = %+v", got[2])
	}
	if got[3].ReplyTo == nil || !got[3].Addressed || got[3].ReplyToText != "ok?" {
		t.Errorf("quote = %+v", got[3])
	}
	if !got[4].Conversation.Direct || got[4].Conversation.ID != "direct:u-ally" || !got[4].Addressed || got[4].Sender.Number != "+3541111111" {
		t.Errorf("direct = %+v", got[4])
	}
	// Delivery receipts are dropped; read receipts come through.
	if r := got[5].Read; r == nil || got[5].Sender.ID != "u-arnar" || len(r.Timestamps) != 2 || r.Timestamps[1] != 556 || got[5].Conversation.ID != "" {
		t.Errorf("read receipt = %+v", got[5])
	}
	lines := f.lines()
	if want := "argv --config "; !strings.HasPrefix(lines[0], want) || !strings.HasSuffix(lines[0], "-a "+botNumber+" jsonRpc") {
		t.Errorf("argv = %q", lines[0])
	}
}

func TestHandlerCanReplyAndProcessRestarts(t *testing.T) {
	// The fake exits after two requests (getUserStatus + one send), so the
	// second message's reply needs a restarted process.
	f, opts := newFake(t, []string{groupMsg(1, "u", "one", "")}, 2)
	tr := New(opts)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var replies []int64
	_ = tr.Receive(ctx, func(ctx context.Context, m chat.Message) error {
		ref, err := tr.Send(ctx, chat.Outgoing{Conversation: m.Conversation, Text: "re: " + m.Text, ReplyTo: &m.Ref})
		if err != nil {
			t.Errorf("send from handler: %v", err)
		}
		replies = append(replies, ref.Timestamp)
		if len(replies) == 2 {
			cancel()
		}
		return nil
	})
	if len(replies) != 2 || replies[0] != 555 {
		t.Fatalf("replies = %v", replies)
	}
	if _, _, restarts := tr.Status(); restarts < 1 {
		t.Fatalf("restarts = %d", restarts)
	}
	var sends int
	for _, l := range f.lines() {
		if strings.HasPrefix(l, "send ") {
			sends++
			if !strings.Contains(l, `"groupId":"`+groupID+`"`) || !strings.Contains(l, `"quoteAuthor":"u"`) {
				t.Errorf("send params = %s", l)
			}
		}
	}
	if sends != 2 {
		t.Errorf("sends = %d", sends)
	}
}

func TestRPCErrorsAndUnknownConversation(t *testing.T) {
	_, opts := newFake(t, nil, 0)
	tr := New(opts)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go tr.Receive(ctx, func(context.Context, chat.Message) error { return nil })
	if err := tr.Typing(ctx, chat.DirectConversation("u"), true); err == nil || !strings.Contains(err.Error(), "nope") {
		t.Fatalf("typing err = %v", err)
	}
	if _, err := tr.Send(ctx, chat.Outgoing{Conversation: chat.Conversation{ID: "weird"}}); err == nil {
		t.Fatal("want error for unknown conversation")
	}
}

func TestGetAttachment(t *testing.T) {
	f, opts := newFake(t, []string{
		groupMsg(1, "u-arnar", "", `,"attachments":[{"contentType":"image/jpeg","filename":null,"id":"abc.jpg","size":3}]`),
	}, 0)
	tr := New(opts)
	got := collect(t, tr, 1)
	want := chat.Attachment{ID: "abc.jpg", ContentType: "image/jpeg", Size: 3}
	if len(got[0].Attachments) != 1 || got[0].Attachments[0] != want || !want.IsImage() {
		t.Fatalf("attachments = %+v", got[0].Attachments)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go tr.Receive(ctx, func(context.Context, chat.Message) error { return nil })
	data, err := tr.GetAttachment(ctx, got[0].Conversation, "abc.jpg")
	if err != nil || string(data) != "img" {
		t.Fatalf("GetAttachment = %q, %v", data, err)
	}
	if lines := f.lines(); !strings.Contains(strings.Join(lines, "\n"), `getAttachment {"groupId":"`+groupID+`","id":"abc.jpg"}`) {
		t.Errorf("requests = %q", lines)
	}
}

func TestSyncMessagesInLinkedMode(t *testing.T) {
	sync := func(ts int64, text string) string {
		return fmt.Sprintf(`{"account":%q,"envelope":{"sourceNumber":%q,"sourceUuid":"me","sourceName":"Arnar","timestamp":%d,"syncMessage":{"sentMessage":{"destination":null,"timestamp":%d,"message":%q,"groupInfo":{"groupId":%q,"groupName":"Test","revision":1,"type":"DELIVER"}}}}}`,
			botNumber, botNumber, ts, ts, text, groupID)
	}
	tr := New(Options{Account: botNumber, AcceptSyncMessages: true})
	tr.rememberSent(555)
	conv := func(data string) (chat.Message, bool) {
		var ev receiveEvent
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			t.Fatal(err)
		}
		return tr.toMessage(ev.Envelope)
	}
	if m, ok := conv(sync(100, "status")); !ok || m.Text != "status" || m.Conversation.ID != "group:"+groupID {
		t.Fatalf("own message from phone not delivered: %+v %v", m, ok)
	}
	if _, ok := conv(sync(555, "echo of the bot's reply")); ok {
		t.Fatal("echo of a message bodi sent was delivered")
	}
	tr.opts.AcceptSyncMessages = false
	if _, ok := conv(sync(101, "status")); ok {
		t.Fatal("sync message delivered with accept_sync_messages off")
	}
}
