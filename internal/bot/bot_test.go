package bot

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/arnarg/bodi/internal/agent"
	"github.com/arnarg/bodi/internal/chat"
	"github.com/arnarg/bodi/internal/config"
	"github.com/arnarg/bodi/internal/database"
	"github.com/arnarg/bodi/internal/domain"
	"github.com/arnarg/bodi/internal/llm"
	"github.com/arnarg/bodi/internal/llm/fake"
	"github.com/arnarg/bodi/internal/module"
	"github.com/arnarg/bodi/internal/profile"
	"github.com/arnarg/bodi/internal/rulematch"
	"github.com/arnarg/bodi/internal/store"
)

// scripted is a transport that delivers fixed messages, then waits for
// the expected number of sends.
type scripted struct {
	msgs  []chat.Message
	gate  chan struct{} // closed to release message index 1.. (lets a run start mid-stream)
	mu    sync.Mutex
	sent  []chat.Outgoing
	sends chan struct{}
	files map[string][]byte // attachment id → content
}

func (s *scripted) Name() string      { return "test" }
func (s *scripted) Self() chat.Sender { return chat.Sender{ID: "bot"} }
func (s *scripted) Receive(ctx context.Context, h chat.Handler) error {
	for i, m := range s.msgs {
		if i == 1 && s.gate != nil {
			<-s.gate
		}
		if err := h(ctx, m); err != nil {
			return err
		}
	}
	return nil
}
func (s *scripted) Send(_ context.Context, m chat.Outgoing) (chat.MessageRef, error) {
	s.mu.Lock()
	s.sent = append(s.sent, m)
	n := len(s.sent)
	s.mu.Unlock()
	if s.sends != nil {
		s.sends <- struct{}{}
	}
	return chat.MessageRef{AuthorID: "bot", Timestamp: int64(1000 + n)}, nil
}
func (s *scripted) React(context.Context, chat.Conversation, chat.MessageRef, string) error {
	return nil
}
func (s *scripted) Typing(context.Context, chat.Conversation, bool) error { return nil }
func (s *scripted) GetAttachment(_ context.Context, _ chat.Conversation, id string) ([]byte, error) {
	if b, ok := s.files[id]; ok {
		return b, nil
	}
	return nil, errors.New("no such attachment")
}

func newBot(t *testing.T, tr chat.Transport, model llm.Model, profiles ...config.Profile) *Bot {
	t.Helper()
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "b.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := database.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	st := store.New(db)
	if err := st.SeedHousehold(ctx, config.Household{Members: []config.Member{{Name: "Arnar", Role: "adult", ChatID: "u-arnar"}, {Name: "Ally", Role: "adult", ChatID: "u-ally"}}}); err != nil {
		t.Fatal(err)
	}
	reg := agent.NewRegistry()
	noop := func(context.Context, agent.Env, json.RawMessage) (string, error) { return "", nil }
	_ = reg.Add(agent.Tool{Name: "x.y", Guidance: "- Use x.y wisely.", Run: noop})
	_ = reg.Add(agent.Tool{Name: "z.w", Guidance: "- z guidance.", Run: noop})
	for i := range profiles {
		if profiles[i].MaxSteps == 0 {
			profiles[i].MaxSteps, profiles[i].History = 4, 40
		}
	}
	r, err := profile.Build(&config.Config{Profiles: profiles, Household: config.Household{Members: []config.Member{{Name: "Arnar"}, {Name: "Ally"}}}}, reg)
	if err != nil {
		t.Fatal(err)
	}
	return &Bot{Transport: tr, Store: st, Router: r, Runner: &agent.Runner{Model: model}, Now: func() time.Time { return time.Unix(1_800_000_000, 0) }}
}

func msg(conv chat.Conversation, from string, ts int64, text string, addressed bool) chat.Message {
	return chat.Message{Conversation: conv, Sender: chat.Sender{ID: from, Name: from}, Ref: chat.MessageRef{AuthorID: from, Timestamp: ts}, Text: text, Addressed: addressed}
}

func TestUnroutedGroupIsIgnored(t *testing.T) {
	g := chat.GroupConversation("g1")
	other := chat.GroupConversation("elsewhere")
	tr := &scripted{msgs: []chat.Message{msg(other, "u-arnar", 1, "@bodi hi", true), msg(g, "u-arnar", 2, "@bodi hi", true)}}
	model := &fake.Model{Func: func(string, []llm.Message, []llm.ToolSchema) (*llm.Response, error) {
		return &llm.Response{Content: "hello"}, nil
	}}
	b := newBot(t, tr, model, config.Profile{Name: "p", Conversations: []string{"group:g1"}})
	if err := b.Serve(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(tr.sent) != 1 || tr.sent[0].Conversation.ID != "group:g1" {
		t.Fatalf("sent = %+v", tr.sent)
	}
	var n int
	_ = b.Store.DB().QueryRow(`SELECT COUNT(*) FROM messages WHERE conversation_id = 'group:elsewhere'`).Scan(&n)
	if n != 0 {
		t.Fatal("unrouted conversation was logged")
	}
}

func TestQueuedMessagesBatchIntoOneRun(t *testing.T) {
	g := chat.GroupConversation("g1")
	release := make(chan struct{})
	tr := &scripted{gate: make(chan struct{}), msgs: []chat.Message{
		msg(g, "u-arnar", 1, "@bodi first", true),
		msg(g, "u-ally", 2, "@bodi second", true),
		msg(g, "u-arnar", 3, "@bodi third", true),
	}}
	var mu sync.Mutex
	var seen [][]string
	model := &fake.Model{Func: func(_ string, msgs []llm.Message, _ []llm.ToolSchema) (*llm.Response, error) {
		var texts []string
		for _, m := range msgs[1:] {
			texts = append(texts, m.Content)
		}
		mu.Lock()
		seen = append(seen, texts)
		first := len(seen) == 1
		mu.Unlock()
		if first {
			close(tr.gate) // deliver the rest while this run is in progress
			<-release
		}
		return &llm.Response{Content: "ok"}, nil
	}}
	b := newBot(t, tr, model, config.Profile{Name: "p", Conversations: []string{"group:g1"}})
	go func() { time.Sleep(100 * time.Millisecond); close(release) }()
	if err := b.Serve(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 2 {
		t.Fatalf("runs = %d: %v", len(seen), seen)
	}
	// Run 1 sees only the first message: the others are logged while it
	// runs, but its history is bounded by log id, so nothing is answered twice.
	if strings.Join(seen[0], "|") != "Arnar: @bodi first" {
		t.Errorf("run 1 history = %v", seen[0])
	}
	// Run 2 answers both queued messages; its own earlier reply is in log
	// order (it was sent after they arrived).
	if got := strings.Join(seen[1], "|"); got != "Arnar: @bodi first|Ally: @bodi second|Arnar: @bodi third|ok" {
		t.Errorf("run 2 history = %s", got)
	}
	if len(tr.sent) != 2 {
		t.Errorf("sent = %+v", tr.sent)
	}
}

func TestReplyPolicies(t *testing.T) {
	g := chat.GroupConversation("g1")
	h := chat.GroupConversation("g2")
	tr := &scripted{msgs: []chat.Message{
		msg(g, "u-arnar", 1, "chatting", false), // addressed policy: ignored
		msg(h, "u-arnar", 2, "chatting", false), // auto: model says NO_REPLY
		msg(h, "u-ally", 3, "bodi, thoughts?", false),
	}}
	model := &fake.Model{Func: func(_ string, msgs []llm.Message, _ []llm.ToolSchema) (*llm.Response, error) {
		if !strings.Contains(msgs[0].Content, NoReply) {
			t.Error("auto profile prompt lacks the NO_REPLY instruction")
		}
		if strings.Contains(msgs[len(msgs)-1].Content, "thoughts") {
			return &llm.Response{Content: "Sure!"}, nil
		}
		return &llm.Response{Content: NoReply}, nil
	}}
	b := newBot(t, tr, model,
		config.Profile{Name: "quiet", Conversations: []string{"group:g1"}},
		config.Profile{Name: "chatty", Conversations: []string{"group:g2"}, Reply: config.ReplyAuto})
	if err := b.Serve(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(tr.sent) != 1 || tr.sent[0].Text != "Sure!" {
		t.Fatalf("sent = %+v", tr.sent)
	}
}

func TestNotifyOnlyWhereAllowed(t *testing.T) {
	ctx := context.Background()
	tr := &scripted{}
	b := newBot(t, tr, &fake.Model{},
		config.Profile{Name: "assistant", Conversations: []string{"dm:*"}, Tools: []string{"x.*"}},
		config.Profile{Name: "family", Conversations: []string{"group:g1"}})
	arnar, _, _ := b.Store.PersonByName(ctx, "Arnar")
	dm := chat.DirectConversation("u-arnar")

	// Arnar has never written in the chat: refused.
	if _, err := b.Notify(ctx, "x", dm.ID, arnar.ID, module.Notice{Text: "hi"}); !errors.Is(err, module.ErrNotAllowed) {
		t.Fatalf("err = %v", err)
	}
	if err := b.Handle(ctx, msg(dm, "u-arnar", 1, "hello", false)); err != nil {
		t.Fatal(err)
	}
	sent, err := b.Notify(ctx, "x", dm.ID, arnar.ID, module.Notice{Text: "⏰ hi"})
	if err != nil {
		t.Fatal(err)
	}
	if sent.NoticeID == 0 {
		t.Fatal("notice not recorded")
	}
	if len(tr.sent) != 1 || tr.sent[0].Conversation.ID != dm.ID || tr.sent[0].Text != "⏰ hi" {
		t.Fatalf("sent = %+v", tr.sent)
	}
	// The notification is in the log, so the next run sees it as context.
	var n int
	_ = b.Store.DB().QueryRow(`SELECT COUNT(*) FROM messages WHERE direction = 'out' AND body = '⏰ hi'`).Scan(&n)
	if n != 1 {
		t.Fatal("notification not logged")
	}

	ally, _, _ := b.Store.PersonByName(ctx, "Ally")
	for name, args := range map[string]struct {
		mod, conv string
		person    int64
	}{
		"module the profile doesn't use":       {"other", dm.ID, arnar.ID},
		"group whose profile lacks the module": {"x", "group:g1", arnar.ID},
		"someone else's direct chat":           {"x", dm.ID, ally.ID},
		"unknown person":                       {"x", dm.ID, 999},
		"malformed conversation":               {"x", "u-arnar", arnar.ID},
	} {
		if _, err := b.Notify(ctx, args.mod, args.conv, args.person, module.Notice{Text: "x"}); !errors.Is(err, module.ErrNotAllowed) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
	if len(tr.sent) != 1 {
		t.Fatalf("sent = %+v", tr.sent)
	}
}

type reactor struct{ got []module.Reaction }

func (r *reactor) OnReaction(_ context.Context, rx module.Reaction) error {
	r.got = append(r.got, rx)
	return nil
}

func TestReactionsReachOnlyTheNoticeModule(t *testing.T) {
	ctx := context.Background()
	tr := &scripted{}
	model := &fake.Model{Func: func(string, []llm.Message, []llm.ToolSchema) (*llm.Response, error) {
		t.Error("a reaction started an agent run")
		return &llm.Response{Content: "x"}, nil
	}}
	b := newBot(t, tr, model, config.Profile{Name: "family", Conversations: []string{"group:g1"}, Tools: []string{"x.*"}})
	x, other := &reactor{}, &reactor{}
	b.Reactors = map[string]module.ReactionHandler{"x": x, "other": other}
	g := chat.GroupConversation("g1")
	arnar, _, _ := b.Store.PersonByName(ctx, "Arnar")
	for i, from := range []string{"u-arnar", "u-ally"} {
		if err := b.Handle(ctx, msg(g, from, int64(i+1), "hi", false)); err != nil {
			t.Fatal(err)
		}
	}
	sent, err := b.Notify(ctx, "x", g.ID, arnar.ID, module.Notice{Text: "⏰ Arnar: bins"})
	if err != nil {
		t.Fatal(err)
	}
	notice := chat.MessageRef{AuthorID: "bot", Timestamp: 1001}
	react := func(from string, ts int64, target chat.MessageRef, emoji string, removed bool) {
		t.Helper()
		m := msg(g, from, ts, "", false)
		m.Reaction = &chat.Reaction{Emoji: emoji, Target: target, Removed: removed}
		if err := b.Handle(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	react("u-ally", 10, notice, "👍", false)                                             // not Ally's reminder
	react("u-arnar", 11, chat.MessageRef{AuthorID: "u-ally", Timestamp: 2}, "👍", false) // not a notice
	react("u-arnar", 12, notice, "👍", false)
	react("u-arnar", 12, notice, "👍", false) // the same reaction delivered twice
	react("u-arnar", 13, notice, "👍", true)
	if len(other.got) != 0 {
		t.Fatalf("another module got %+v", other.got)
	}
	if len(x.got) != 2 || x.got[0].NoticeID != sent.NoticeID || x.got[0].Person.ID != arnar.ID || x.got[0].Emoji != "👍" ||
		x.got[0].Removed || !x.got[1].Removed {
		t.Fatalf("x got %+v", x.got)
	}
	// Every reaction is still logged as context.
	var n int
	_ = b.Store.DB().QueryRow(`SELECT COUNT(*) FROM messages WHERE kind = 'reaction'`).Scan(&n)
	if n != 4 {
		t.Fatalf("logged %d reactions", n)
	}
}

func TestHistoryShowsNewestImages(t *testing.T) {
	g := chat.GroupConversation("g1")
	photo := func(ts int64, id, caption string) chat.Message {
		m := msg(g, "u-arnar", ts, caption, false)
		m.Attachments = []chat.Attachment{{ID: id, ContentType: "image/jpeg", Size: 3}}
		return m
	}
	pdf := msg(g, "u-ally", 5, "", false)
	pdf.Attachments = []chat.Attachment{{ID: "doc", ContentType: "application/pdf", Filename: "menu.pdf"}}
	tr := &scripted{
		msgs: []chat.Message{
			photo(1, "oldest", "first"),
			photo(2, "old", ""),
			photo(3, "gone", "lost"),
			pdf,
			photo(6, "new", "@bodi what is this?"),
		},
		files: map[string][]byte{"oldest": []byte("x"), "old": []byte("old"), "new": []byte("new")},
	}
	tr.msgs[4].Addressed = true // only the last message triggers a run
	model := &fake.Model{Func: func(string, []llm.Message, []llm.ToolSchema) (*llm.Response, error) {
		return &llm.Response{Content: "a cat"}, nil
	}}
	two := 2
	b := newBot(t, tr, model, config.Profile{Name: "g", Conversations: []string{"group:g1"}, Images: &two})
	if err := b.Serve(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(model.Calls) != 1 {
		t.Fatalf("runs = %d, want 1", len(model.Calls))
	}
	call := model.LastCall()
	if !strings.Contains(call.Messages[0].Content, "Photos people send") {
		t.Error("system prompt doesn't mention photos")
	}
	want := []struct{ text, imgs string }{
		{"Arnar: [sent a photo (not shown)] first", ""}, // budget spent on newer ones
		{"Arnar: [sent a photo]", "old"},
		{"Arnar: [sent a photo (couldn't load it)] lost", ""}, // a failed fetch doesn't use the budget
		{"Ally: [sent a file: menu.pdf]", ""},
		{"Arnar: [sent a photo] @bodi what is this?", "new"},
	}
	hist := call.Messages[1:]
	if len(hist) != len(want) {
		t.Fatalf("history has %d messages, want %d", len(hist), len(want))
	}
	for i, w := range want {
		var imgs []string
		for _, im := range hist[i].Images {
			if im.MIMEType != "image/jpeg" {
				t.Errorf("message %d: mime %q", i, im.MIMEType)
			}
			imgs = append(imgs, string(im.Data))
		}
		if hist[i].Content != w.text || strings.Join(imgs, ",") != w.imgs {
			t.Errorf("message %d = %q images %v; want %q images %q", i, hist[i].Content, imgs, w.text, w.imgs)
		}
	}
}

type reader struct{ got []module.Read }

func (r *reader) OnRead(_ context.Context, rd module.Read) error {
	r.got = append(r.got, rd)
	return nil
}

func TestReadReceiptsReachOnlyTheNoticeModule(t *testing.T) {
	ctx := context.Background()
	tr := &scripted{}
	b := newBot(t, tr, &fake.Model{}, config.Profile{Name: "assistant", Conversations: []string{"dm:*"}, Tools: []string{"x.*"}})
	x := &reader{}
	b.Readers = map[string]module.ReadHandler{"x": x}
	dm := chat.DirectConversation("u-arnar")
	arnar, _, _ := b.Store.PersonByName(ctx, "Arnar")
	if err := b.Handle(ctx, msg(dm, "u-arnar", 1, "hello", false)); err != nil {
		t.Fatal(err)
	}
	if err := b.Handle(ctx, msg(chat.DirectConversation("u-ally"), "u-ally", 2, "hi", false)); err != nil {
		t.Fatal(err)
	}
	sent, err := b.Notify(ctx, "x", dm.ID, arnar.ID, module.Notice{Text: "⏰ bins"}) // ts 1001
	if err != nil {
		t.Fatal(err)
	}
	read := func(from string, ts ...int64) {
		t.Helper()
		if err := b.Handle(ctx, chat.Message{Sender: chat.Sender{ID: from}, Read: &chat.ReadReceipt{Timestamps: ts}}); err != nil {
			t.Fatal(err)
		}
	}
	read("u-ally", 1001)     // not Ally's notice
	read("u-stranger", 1001) // unknown sender
	read("u-arnar", 999, 1001)
	if len(x.got) != 1 || x.got[0].NoticeID != sent.NoticeID || x.got[0].Person.ID != arnar.ID {
		t.Fatalf("x got %+v", x.got)
	}
	// Receipts aren't messages: not logged, no runs.
	var n int
	_ = b.Store.DB().QueryRow(`SELECT COUNT(*) FROM messages`).Scan(&n)
	if n != 3 {
		t.Fatalf("logged %d messages", n)
	}
}

func TestVoiceMessagesAreTranscribedOnce(t *testing.T) {
	g := chat.GroupConversation("g1")
	voice := func(ts int64, id string) chat.Message {
		m := msg(g, "u-arnar", ts, "", false)
		m.Attachments = []chat.Attachment{{ID: id, ContentType: "audio/aac", Size: 3}}
		return m
	}
	ask := msg(g, "u-ally", 3, "@bodi what did he say?", true)
	ask.ReplyTo = &chat.MessageRef{AuthorID: "u-arnar", Timestamp: 1}
	tr := &scripted{
		msgs:  []chat.Message{voice(1, "v1"), voice(2, "gone"), ask},
		files: map[string][]byte{"v1": []byte("aac")},
	}
	var transcribed int
	model := &fake.Model{
		Func: func(string, []llm.Message, []llm.ToolSchema) (*llm.Response, error) {
			return &llm.Response{Content: "pizza"}, nil
		},
		TranscribeFunc: func(model string, a llm.Audio) (*llm.Transcription, error) {
			transcribed++
			if model != "stt" || a.Format != "aac" || string(a.Data) != "aac" {
				t.Errorf("transcribe %s %+v", model, a)
			}
			return &llm.Transcription{Text: " Let's have pizza tonight.\n", Seconds: 2, Usage: llm.Usage{TokensIn: 7}}, nil
		},
	}
	b := newBot(t, tr, model, config.Profile{Name: "g", Conversations: []string{"group:g1"}, Model: "chat"})
	b.Transcriber, b.TranscribeModel = model, "stt"
	if err := b.Serve(context.Background()); err != nil {
		t.Fatal(err)
	}
	call := model.LastCall()
	if call.Model != "chat" || !strings.Contains(call.Messages[0].Content, "[voice message] is followed by") {
		t.Fatalf("last call = %s, system prompt %q", call.Model, call.Messages[0].Content)
	}
	want := []string{
		"Arnar: [voice message] Let's have pizza tonight.",
		"Arnar: [sent a voice message (couldn't transcribe it)]", // retried next run
		`Ally: [replying to Arnar's message "Let's have pizza tonight."] @bodi what did he say?`,
	}
	hist := call.Messages[1:]
	if len(hist) != len(want) {
		t.Fatalf("history has %d messages, want %d", len(hist), len(want))
	}
	for i, w := range want {
		if hist[i].Content != w {
			t.Errorf("message %d = %q, want %q", i, hist[i].Content, w)
		}
	}
	var summary, transcript string
	var tokens int
	if err := b.Store.DB().QueryRow(`SELECT input_summary, transcript_json, tokens_in FROM agent_runs WHERE kind = 'transcribe'`).Scan(&summary, &transcript, &tokens); err != nil {
		t.Fatal(err)
	}
	if summary != "voice message, aac, 0 KB, 2 s" || transcript != `"Let's have pizza tonight."` || tokens != 7 {
		t.Errorf("transcribe run: %s, %s, %d tokens", summary, transcript, tokens)
	}

	// The transcript is kept: the next run doesn't transcribe again.
	p := b.Router.Profiles()[0]
	if _, err := b.history(context.Background(), p, g, 1<<40, nil); err != nil {
		t.Fatal(err)
	}
	if transcribed != 1 {
		t.Errorf("transcribed %d times, want 1", transcribed)
	}
}

func TestVoiceMessagesWithoutTranscribeModel(t *testing.T) {
	g := chat.GroupConversation("g1")
	m := msg(g, "u-arnar", 1, "@bodi listen", true)
	m.Attachments = []chat.Attachment{{ID: "v1", ContentType: "audio/aac"}}
	tr := &scripted{msgs: []chat.Message{m}, files: map[string][]byte{"v1": []byte("aac")}}
	model := &fake.Model{Func: func(string, []llm.Message, []llm.ToolSchema) (*llm.Response, error) {
		return &llm.Response{Content: "sorry"}, nil
	}}
	b := newBot(t, tr, model, config.Profile{Name: "g", Conversations: []string{"group:g1"}})
	if err := b.Serve(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(model.Calls) != 1 {
		t.Fatalf("model calls = %d, want 1", len(model.Calls))
	}
	if got := model.LastCall().Messages[1].Content; got != "Arnar: [sent a voice message (you can't listen to it)] @bodi listen" {
		t.Errorf("history = %q", got)
	}
}

func TestVoiceMessagesAreTranscribedOnArrival(t *testing.T) {
	g := chat.GroupConversation("g1")
	voice := func(from string, ts int64, id string) chat.Message {
		m := msg(g, from, ts, "", false)
		m.Attachments = []chat.Attachment{{ID: id, ContentType: "audio/aac", Size: 3}}
		return m
	}
	said := map[string]string{
		"v1": "Grandma comes on Sunday.",
		"v2": "Hæ Boði, what's for dinner?",  // calls the bot by name
		"v3": "We should ask bodi about it.", // talks about the bot, too late to address it
		"v4": "Bodhi, add milk to the list.", // an alias, from someone outside the household
	}
	files := map[string][]byte{}
	for id := range said {
		files[id] = []byte(id)
	}
	tr := &scripted{
		msgs:  []chat.Message{voice("u-arnar", 1, "v1"), voice("u-ally", 2, "v2"), voice("u-arnar", 3, "v3"), voice("u-guest", 4, "v4")},
		files: files,
	}
	model := &fake.Model{
		Func: func(string, []llm.Message, []llm.ToolSchema) (*llm.Response, error) {
			return &llm.Response{Content: "Fish!"}, nil
		},
		TranscribeFunc: func(_ string, a llm.Audio) (*llm.Transcription, error) {
			return &llm.Transcription{Text: said[string(a.Data)]}, nil
		},
	}
	b := newBot(t, tr, model, config.Profile{Name: "g", Conversations: []string{"group:g1"}})
	b.Transcriber, b.TranscribeModel, b.Aliases = model, "stt", []string{"Bodhi"}
	if err := b.Serve(context.Background()); err != nil {
		t.Fatal(err)
	}
	// Every voice message is in the log as text, answered or not.
	rows, err := b.Store.DB().Query(`SELECT attachments_json FROM messages ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for rows.Next() {
		var js string
		var atts []chat.Attachment
		if err := rows.Scan(&js); err != nil {
			t.Fatal(err)
		}
		_ = json.Unmarshal([]byte(js), &atts)
		if len(atts) == 1 {
			got = append(got, atts[0].Transcript)
		}
	}
	rows.Close()
	if want := []string{said["v1"], said["v2"], said["v3"], said["v4"]}; strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("transcripts = %q, want %q", got, want)
	}
	// Only Ally's message, which calls bodi by name, is answered.
	if len(tr.sent) != 1 || tr.sent[0].Text != "Fish!" {
		t.Fatalf("sent = %+v", tr.sent)
	}
	if !strings.Contains(model.LastCall().Messages[0].Content, "You're answering Ally") {
		t.Errorf("system prompt = %q", model.LastCall().Messages[0].Content)
	}
}

func TestCallsBot(t *testing.T) {
	b := &Bot{Aliases: []string{"Boði", "Bodhi"}}
	for text, want := range map[string]bool{
		"Boði, remind us to buy milk":     true,
		"bóði minntu okkur á mjólkina":    true,
		"Hey BODI, are you there?":        true,
		"OK so Bodhi. Lunch tomorrow?":    true,
		"Did you tell bodi about it?":     false, // fourth word
		"I hurt my body yesterday":        false,
		"The bodies were on the beach":    false,
		"":                                false,
		"Bodi's reminders are great, eh?": true, // close enough
	} {
		if got := b.callsBot(text); got != want {
			t.Errorf("callsBot(%q) = %v, want %v", text, got, want)
		}
	}
}

func TestTriggerReactionAddressesTheBot(t *testing.T) {
	ctx := context.Background()
	g := chat.GroupConversation("g1")
	react := func(from string, ts int64, target chat.MessageRef, emoji string, removed bool) chat.Message {
		m := msg(g, from, ts, "", false)
		m.Reaction = &chat.Reaction{Emoji: emoji, Target: target, Removed: removed}
		return m
	}
	milk := chat.MessageRef{AuthorID: "u-ally", Timestamp: 1}
	tr := &scripted{msgs: []chat.Message{
		msg(g, "u-ally", 1, "we're out of milk", false),
		msg(g, "u-arnar", 2, "and bread", false),
		msg(g, "u-ally", 3, "ok", false),
		react("u-ally", 4, milk, "👍", false),   // not the trigger emoji
		react("u-guest", 5, milk, "🤖", false),  // not a household member
		react("u-arnar", 6, milk, "🤖", true),   // a removal
		react("u-arnar", 7, milk, "🤖️", false), // with a presentation selector
	}}
	model := &fake.Model{Func: func(string, []llm.Message, []llm.ToolSchema) (*llm.Response, error) {
		return &llm.Response{Content: "Noted!"}, nil
	}}
	b := newBot(t, tr, model, config.Profile{Name: "g", Conversations: []string{"group:g1"}, TriggerReaction: "🤖", MaxSteps: 4, History: 3})
	if err := b.Serve(ctx); err != nil {
		t.Fatal(err)
	}
	if len(tr.sent) != 1 || tr.sent[0].ReplyTo == nil || *tr.sent[0].ReplyTo != milk {
		t.Fatalf("sent = %+v", tr.sent)
	}
	call := model.LastCall()
	system := call.Messages[0].Content
	for _, want := range []string{"You're answering Ally.", `Arnar reacted 🤖 to Ally's message "we're out of milk"`} {
		if !strings.Contains(system, want) {
			t.Errorf("system prompt lacks %q:\n%s", want, system)
		}
	}
	// The message reacted to is shown even though it's older than the
	// three newest messages (all reactions here).
	if hist := call.Messages[1:]; len(hist) != 4 || hist[0].Content != "Ally: we're out of milk" ||
		hist[3].Content != `[Arnar reacted 🤖️ to Ally's message "we're out of milk"]` {
		t.Errorf("history = %+v", hist)
	}
	var trigger string
	if err := b.Store.DB().QueryRow(`SELECT trigger FROM agent_runs WHERE kind = 'chat'`).Scan(&trigger); err != nil || trigger != "u-ally@1" {
		t.Errorf("run trigger = %q, %v", trigger, err)
	}

	// An answered message isn't answered again, and the bot's own
	// messages don't trigger a run.
	tr.msgs = []chat.Message{
		react("u-ally", 8, milk, "🤖", false),
		react("u-arnar", 9, chat.MessageRef{AuthorID: "bot", Timestamp: 1001}, "🤖", false),
	}
	if err := b.Serve(ctx); err != nil {
		t.Fatal(err)
	}
	if len(tr.sent) != 1 {
		t.Fatalf("sent = %+v", tr.sent)
	}

	// Reacting to your own message works too.
	tr.msgs = []chat.Message{react("u-arnar", 10, chat.MessageRef{AuthorID: "u-arnar", Timestamp: 2}, "🤖", false)}
	if err := b.Serve(ctx); err != nil {
		t.Fatal(err)
	}
	if len(tr.sent) != 2 || !strings.Contains(model.LastCall().Messages[0].Content, `Arnar reacted 🤖 to their own message "and bread"`) {
		t.Fatalf("sent = %+v", tr.sent)
	}
}

type magic struct{ asked int }

func (m *magic) Trigger(_ context.Context, author domain.Person, msg chat.Message) (module.Trigger, bool) {
	m.asked++
	if strings.Contains(msg.Text, "magic") {
		return module.Trigger{Ref: "rule 7", Text: "Sparkle at magic."}, true
	}
	return module.Trigger{}, false
}

func TestRulesWakeTheBot(t *testing.T) {
	ctx := context.Background()
	g := chat.GroupConversation("g1")
	tr := &scripted{}
	var systems []string
	model := &fake.Model{Func: func(_ string, msgs []llm.Message, _ []llm.ToolSchema) (*llm.Response, error) {
		systems = append(systems, msgs[0].Content)
		if strings.Contains(msgs[0].Content, "matched rule 7") {
			return &llm.Response{Content: "✨"}, nil
		}
		return &llm.Response{Content: NoReply}, nil
	}}
	b := newBot(t, tr, model, config.Profile{Name: "g", Conversations: []string{"group:g1"}, Tools: []string{"x.*"}, Rules: []config.Rule{
		{Text: "Keep it short."},
		{Text: "Import Instagram links.", PerHour: 1, Match: &config.RuleMatch{From: "arnar", Spec: rulematch.Spec{LinkHosts: []string{"instagram.com"}}}},
	}})
	mg := &magic{}
	b.Triggerers = map[string]module.Triggerer{"x": mg, "z": &magic{}}
	send := func(from string, ts int64, text string) {
		t.Helper()
		tr.msgs = []chat.Message{msg(g, from, ts, text, strings.HasPrefix(text, "@bodi"))}
		if err := b.Serve(ctx); err != nil {
			t.Fatal(err)
		}
	}

	send("u-ally", 1, "https://instagram.com/p/1") // from someone else
	if len(systems) != 0 {
		t.Fatalf("woke for Ally's link:\n%s", systems[0])
	}
	send("u-arnar", 2, "https://www.instagram.com/p/2")
	if len(systems) != 1 {
		t.Fatalf("runs = %d, want 1", len(systems))
	}
	for _, want := range []string{
		"## Context\n- House rules for this chat (set by the admin; they win over rules added in chat):\n  - house rule 1: Keep it short.\n  - house rule 2: Import Instagram links. (wakes you for links to instagram.com from Arnar)\n",
		`- You weren't addressed, but Arnar's message "https://www.instagram.com/p/2" matched house rule 2 ("Import Instagram links."). Do what that rule says and nothing more. If it doesn't apply after all, answer exactly NO_REPLY.`,
		"## x\n- Use x.y wisely.\n",
	} {
		if !strings.Contains(systems[0], want) {
			t.Errorf("system prompt lacks %q:\n%s", want, systems[0])
		}
	}
	if strings.Contains(systems[0], "z guidance") {
		t.Error("guidance of a tool the profile doesn't allow")
	}
	if len(tr.sent) != 0 {
		t.Fatalf("NO_REPLY was sent: %+v", tr.sent)
	}
	var summary string
	_ = b.Store.DB().QueryRow(`SELECT input_summary FROM agent_runs`).Scan(&summary)
	if summary != "[house rule 2] https://www.instagram.com/p/2" {
		t.Errorf("run summary = %q", summary)
	}

	send("u-arnar", 3, "https://instagram.com/p/3") // per_hour: 1
	if len(systems) != 1 {
		t.Fatal("house rule 2 woke the bot twice in an hour")
	}
	send("u-ally", 4, "some magic please")
	if len(systems) != 2 || !strings.Contains(systems[1], `matched rule 7 ("Sparkle at magic.")`) {
		t.Fatalf("module rule: runs = %d", len(systems))
	}
	if len(tr.sent) != 1 || tr.sent[0].Text != "✨" {
		t.Fatalf("sent = %+v", tr.sent)
	}
	send("u-ally", 5, "nothing to see")
	if len(systems) != 2 {
		t.Fatal("woke for a message no rule matches")
	}
	send("u-guest", 6, "magic from a stranger")
	if len(systems) != 2 {
		t.Fatal("a stranger's message triggered a rule")
	}
	asked := mg.asked
	send("u-ally", 7, "@bodi magic, addressed")
	if mg.asked != asked {
		t.Error("rules were checked for an addressed message")
	}
}
