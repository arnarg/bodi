// Package signalcli is the chat transport for Signal. It runs signal-cli as
// a supervised child process in JSON-RPC mode (`signal-cli -a +NUMBER
// jsonRpc`) and talks to it over stdin/stdout: no listening port, so only
// bodi can drive the account (docs/design.md §4.2).
package signalcli

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"os/exec"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/arnarg/bodi/internal/chat"
)

// Options configures the transport.
type Options struct {
	// Command is the argv prefix, e.g. ["signal-cli", "--config", "/var/lib/bodi/signal-cli"].
	// "-a <Account> jsonRpc" is appended.
	Command []string
	Account string // bot's phone number
	BotName string // shown in place of mentions of the bot
	// AcceptSyncMessages delivers messages sent from the account's other
	// devices (linked-device test setup).
	AcceptSyncMessages bool
	// PingInterval is how often a liveness RPC is sent; a process that
	// doesn't answer within PingTimeout is killed and restarted.
	PingInterval time.Duration
	PingTimeout  time.Duration
	Log          *slog.Logger
}

// Transport implements chat.Transport over a signal-cli child process.
type Transport struct {
	opts Options
	log  *slog.Logger

	mu        sync.Mutex
	cur       *client       // nil while no process is up
	ready     chan struct{} // closed when cur becomes non-nil
	selfID    string        // bot ACI, discovered per process start
	sent      map[int64]bool
	sentOrder []int64
	upSince   time.Time
	restarts  int

	selfOnce  sync.Once
	selfReady chan struct{} // closed after the first ACI lookup attempt
}

// New returns a transport. Nothing runs until Receive.
func New(o Options) *Transport {
	if len(o.Command) == 0 {
		o.Command = []string{"signal-cli"}
	}
	if o.BotName == "" {
		o.BotName = "bodi"
	}
	if o.PingInterval == 0 {
		o.PingInterval = time.Minute
	}
	if o.PingTimeout == 0 {
		o.PingTimeout = 30 * time.Second
	}
	log := o.Log
	if log == nil {
		log = slog.Default()
	}
	return &Transport{opts: o, log: log, ready: make(chan struct{}), sent: map[int64]bool{}, selfReady: make(chan struct{})}
}

func (t *Transport) Name() string { return "signal" }

func (t *Transport) Self() chat.Sender {
	t.mu.Lock()
	defer t.mu.Unlock()
	return chat.Sender{ID: t.selfID, Number: t.opts.Account, Name: t.opts.BotName}
}

// Argv is the full command line of the child process.
func (t *Transport) Argv() []string {
	argv := append([]string{}, t.opts.Command...)
	if t.opts.Account != "" {
		argv = append(argv, "-a", t.opts.Account)
	}
	return append(argv, "jsonRpc")
}

// Status reports whether a process is up, since when, and how many times
// it has been restarted.
func (t *Transport) Status() (up bool, since time.Time, restarts int) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.cur != nil, t.upSince, t.restarts
}

// Call invokes a JSON-RPC method on the running process, waiting (until
// ctx ends) for one to be up.
func (t *Transport) Call(ctx context.Context, method string, params, out any) error {
	c, err := t.client(ctx)
	if err != nil {
		return err
	}
	return c.Call(ctx, method, params, out)
}

func (t *Transport) client(ctx context.Context) (*client, error) {
	for {
		t.mu.Lock()
		c, ready := t.cur, t.ready
		t.mu.Unlock()
		if c != nil {
			return c, nil
		}
		select {
		case <-ready:
		case <-ctx.Done():
			return nil, fmt.Errorf("signal-cli not running: %w", ctx.Err())
		}
	}
}

// Receive runs signal-cli, restarting it with backoff whenever it exits,
// and delivers incoming messages to h until ctx ends.
func (t *Transport) Receive(ctx context.Context, h chat.Handler) error {
	// Buffered so the read loop never waits on a slow handler; see
	// client.readLoop. signal-cli has already acknowledged these messages
	// to the Signal server, so a crash loses whatever is still buffered:
	// the handler should persist first (the bot does).
	notify := make(chan json.RawMessage, 1024)
	dispatched := make(chan struct{})
	go func() {
		defer close(dispatched)
		// Mentions and quotes of the bot carry only its ACI, so hold the
		// first events until the ACI lookup has been tried.
		select {
		case <-t.selfReady:
		case <-time.After(30 * time.Second):
		case <-ctx.Done():
		}
		for params := range notify {
			t.handleEvent(ctx, params, h)
		}
	}()
	defer func() { close(notify); <-dispatched }()

	backoff := time.Second
	for {
		started := time.Now()
		err := t.runOnce(ctx, notify)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if time.Since(started) > 2*time.Minute {
			backoff = time.Second
		}
		t.log.Warn("signal-cli exited; restarting", "err", err, "in", backoff.String())
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, time.Minute)
	}
}

// runOnce runs one process until it exits.
func (t *Transport) runOnce(ctx context.Context, notify chan<- json.RawMessage) error {
	pctx, cancel := context.WithCancel(ctx)
	defer cancel()
	p, err := start(pctx, t.Argv(), notify, t.log)
	if err != nil {
		return err
	}
	t.mu.Lock()
	t.cur = p.client
	t.upSince = time.Now()
	close(t.ready)
	t.mu.Unlock()
	defer func() {
		t.mu.Lock()
		t.cur = nil
		t.ready = make(chan struct{})
		t.restarts++
		t.mu.Unlock()
	}()
	t.log.Info("signal-cli started", "pid", p.cmd.Process.Pid)

	go t.discoverSelf(pctx, p.client)
	ticker := time.NewTicker(t.opts.PingInterval)
	defer ticker.Stop()
	for {
		select {
		case err := <-p.done:
			return err
		case <-ticker.C:
			if err := t.ping(pctx, p.client); err != nil {
				t.log.Error("signal-cli unresponsive; killing it", "err", err)
				cancel()
				return <-p.done
			}
		}
	}
}

// ping checks the process still answers. An RPC error still proves
// liveness; only a timeout or a dead pipe counts as failure.
func (t *Transport) ping(ctx context.Context, c *client) error {
	ctx, cancel := context.WithTimeout(ctx, t.opts.PingTimeout)
	defer cancel()
	err := c.Call(ctx, "version", nil, nil)
	if _, isRPC := err.(*RPCError); isRPC {
		return nil
	}
	return err
}

// discoverSelf looks up the bot's ACI so mentions and quote-replies of the
// bot (which carry only the ACI) can be recognized. Best-effort.
func (t *Transport) discoverSelf(ctx context.Context, c *client) {
	defer t.selfOnce.Do(func() { close(t.selfReady) })
	if t.opts.Account == "" {
		return
	}
	var res []struct {
		Number string `json:"number"`
		UUID   string `json:"uuid"`
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := c.Call(ctx, "getUserStatus", map[string]any{"recipient": []string{t.opts.Account}}, &res); err != nil {
		t.log.Warn("signal: could not look up own ACI; @-mentions may go unnoticed", "err", err)
		return
	}
	if len(res) > 0 && res[0].UUID != "" {
		t.mu.Lock()
		t.selfID = res[0].UUID
		t.mu.Unlock()
	}
}

func (t *Transport) handleEvent(ctx context.Context, params json.RawMessage, h chat.Handler) {
	var ev receiveEvent
	if err := json.Unmarshal(params, &ev); err != nil {
		t.log.Warn("signal: undecodable event", "err", err)
		return
	}
	if ev.Exception != nil {
		t.log.Warn("signal: envelope exception", "type", ev.Exception.Type, "message", ev.Exception.Message)
	}
	msg, ok := t.toMessage(ev.Envelope)
	if !ok {
		return
	}
	if err := h(ctx, msg); err != nil {
		t.log.Error("signal: handler failed", "err", err, "from", msg.Sender.Name)
	}
}

// toMessage converts an envelope into a chat message, dropping everything
// that isn't a message or a read receipt (delivery receipts, typing,
// calls, stories, group updates). Routing (which conversations bodi
// answers in) is the bot's job.
func (t *Transport) toMessage(env *envelope) (chat.Message, bool) {
	if env == nil {
		return chat.Message{}, false
	}
	if rc := env.ReceiptMessage; rc != nil {
		if !rc.IsRead || len(rc.Timestamps) == 0 {
			return chat.Message{}, false
		}
		return chat.Message{
			Sender: chat.Sender{ID: firstNonEmpty(env.SourceUUID, env.SourceNumber), Number: env.SourceNumber, Name: env.SourceName},
			SentAt: time.UnixMilli(rc.When),
			Read:   &chat.ReadReceipt{Timestamps: rc.Timestamps},
		}, true
	}
	data, fromSelf := env.DataMessage, false
	if data == nil && env.SyncMessage != nil && env.SyncMessage.SentMessage != nil && t.opts.AcceptSyncMessages {
		sm := env.SyncMessage.SentMessage
		if t.wasSentByUs(sm.Timestamp) {
			return chat.Message{}, false
		}
		data, fromSelf = &sm.dataMessage, true
	}
	if data == nil {
		return chat.Message{}, false
	}

	sender := chat.Sender{ID: firstNonEmpty(env.SourceUUID, env.SourceNumber), Number: env.SourceNumber, Name: env.SourceName}
	var conv chat.Conversation
	switch {
	case data.GroupInfo != nil:
		conv = chat.GroupConversation(data.GroupInfo.GroupID)
		conv.Title = data.GroupInfo.GroupName
	case fromSelf:
		dest := env.SyncMessage.SentMessage
		conv = chat.DirectConversation(firstNonEmpty(dest.DestinationUUID, dest.DestinationNumber))
	default:
		conv = chat.DirectConversation(sender.ID)
	}

	m := chat.Message{
		Conversation: conv,
		Sender:       sender,
		Ref:          chat.MessageRef{AuthorID: sender.ID, Timestamp: data.Timestamp},
		SentAt:       time.UnixMilli(data.Timestamp),
		Text:         t.renderMentions(data),
		Addressed:    conv.Direct,
	}
	for _, mn := range data.Mentions {
		if t.isSelf(mn.UUID, mn.Number) {
			m.Addressed = true
		}
	}
	if q := data.Quote; q != nil {
		m.ReplyTo = &chat.MessageRef{AuthorID: firstNonEmpty(q.AuthorUUID, q.AuthorNumber), Timestamp: q.ID}
		m.ReplyToText = q.Text
		if t.isSelf(q.AuthorUUID, q.AuthorNumber) {
			m.Addressed = true
		}
	}
	if r := data.Reaction; r != nil {
		m.Reaction = &chat.Reaction{
			Emoji:   r.Emoji,
			Target:  chat.MessageRef{AuthorID: firstNonEmpty(r.TargetAuthorUUID, r.TargetAuthorNumber), Timestamp: r.TargetSentTimestamp},
			Removed: r.IsRemove,
		}
	}
	for _, a := range data.Attachments {
		m.Attachments = append(m.Attachments, chat.Attachment{ID: a.ID, ContentType: a.ContentType, Filename: deref(a.Filename), Size: derefI(a.Size)})
	}
	if m.Text == "" && m.Reaction == nil && len(m.Attachments) == 0 {
		return chat.Message{}, false // group updates, profile key updates, deletes, …
	}
	return m, true
}

// renderMentions replaces mention placeholders (U+FFFC) with @names so the
// text reads naturally in logs and prompts. Signal measures mention start
// and length in UTF-16 code units.
func (t *Transport) renderMentions(d *dataMessage) string {
	if len(d.Mentions) == 0 || !strings.ContainsRune(d.Message, '￼') {
		return d.Message
	}
	units := utf16.Encode([]rune(d.Message))
	var b strings.Builder
	last := 0
	for _, mn := range d.Mentions { // signal-cli lists mentions in text order
		if mn.Start < last || mn.Length < 0 || mn.Start+mn.Length > len(units) {
			return d.Message
		}
		b.WriteString(string(utf16.Decode(units[last:mn.Start])))
		name := firstNonEmpty(mn.Name, mn.Number, "someone")
		if t.isSelf(mn.UUID, mn.Number) {
			name = t.opts.BotName
		}
		b.WriteString("@" + name)
		last = mn.Start + mn.Length
	}
	b.WriteString(string(utf16.Decode(units[last:])))
	return b.String()
}

func (t *Transport) isSelf(uuid, number string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return (uuid != "" && uuid == t.selfID) || (number != "" && number == t.opts.Account)
}

// target builds the recipient params for a conversation.
func target(conv chat.Conversation) (map[string]any, error) {
	if id, ok := conv.GroupID(); ok {
		return map[string]any{"groupId": id}, nil
	}
	if id, ok := conv.Peer(); ok {
		return map[string]any{"recipient": []string{id}}, nil
	}
	return nil, fmt.Errorf("signal: unknown conversation %q", conv.ID)
}

func (t *Transport) Send(ctx context.Context, m chat.Outgoing) (chat.MessageRef, error) {
	params, err := target(m.Conversation)
	if err != nil {
		return chat.MessageRef{}, err
	}
	params["message"] = m.Text
	if m.ReplyTo != nil {
		params["quoteTimestamp"] = m.ReplyTo.Timestamp
		params["quoteAuthor"] = m.ReplyTo.AuthorID
	}
	var res struct {
		Timestamp int64 `json:"timestamp"`
	}
	if err := t.Call(ctx, "send", params, &res); err != nil {
		return chat.MessageRef{}, err
	}
	t.rememberSent(res.Timestamp)
	return chat.MessageRef{AuthorID: t.Self().ID, Timestamp: res.Timestamp}, nil
}

func (t *Transport) React(ctx context.Context, conv chat.Conversation, tgt chat.MessageRef, emoji string) error {
	params, err := target(conv)
	if err != nil {
		return err
	}
	params["emoji"] = emoji
	params["targetAuthor"] = tgt.AuthorID
	params["targetTimestamp"] = tgt.Timestamp
	var res struct {
		Timestamp int64 `json:"timestamp"`
	}
	if err := t.Call(ctx, "sendReaction", params, &res); err != nil {
		return err
	}
	t.rememberSent(res.Timestamp)
	return nil
}

// GetAttachment fetches a received attachment. signal-cli downloads
// attachments on receipt and returns them base64-encoded.
func (t *Transport) GetAttachment(ctx context.Context, conv chat.Conversation, id string) ([]byte, error) {
	params, err := target(conv)
	if err != nil {
		return nil, err
	}
	params["id"] = id
	var res struct {
		Data string `json:"data"`
	}
	if err := t.Call(ctx, "getAttachment", params, &res); err != nil {
		return nil, err
	}
	return base64.StdEncoding.DecodeString(res.Data)
}

func (t *Transport) Typing(ctx context.Context, conv chat.Conversation, on bool) error {
	params, err := target(conv)
	if err != nil {
		return err
	}
	if !on {
		params["stop"] = true
	}
	return t.Call(ctx, "sendTyping", params, nil)
}

const maxRemembered = 512

func (t *Transport) rememberSent(ts int64) {
	if ts == 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sent[ts] = true
	t.sentOrder = append(t.sentOrder, ts)
	if len(t.sentOrder) > maxRemembered {
		delete(t.sent, t.sentOrder[0])
		t.sentOrder = t.sentOrder[1:]
	}
}

func (t *Transport) wasSentByUs(ts int64) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.sent[ts]
}

// Group is one entry of listGroups.
type Group struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	IsMember bool   `json:"isMember"`
}

// ListGroups returns the groups the account knows.
func (t *Transport) ListGroups(ctx context.Context) ([]Group, error) {
	var groups []Group
	err := t.Call(ctx, "listGroups", nil, &groups)
	return groups, err
}

// ListGroupsOnce runs `signal-cli … -o json listGroups` as a one-shot
// command. Unlike starting jsonRpc it doesn't receive (and so doesn't
// acknowledge) pending messages, which makes it safe for health checks.
// Never run it while the bot is serving: signal-cli doesn't support two
// processes on one data directory.
func (t *Transport) ListGroupsOnce(ctx context.Context) ([]Group, error) {
	argv := append([]string{}, t.opts.Command...)
	if t.opts.Account != "" {
		argv = append(argv, "-a", t.opts.Account)
	}
	argv = append(argv, "-o", "json", "listGroups")
	out, err := exec.CommandContext(ctx, argv[0], argv[1:]...).Output()
	if err != nil {
		if ee, ok := err.(*exec.ExitError); ok && len(ee.Stderr) > 0 {
			return nil, fmt.Errorf("%s: %w: %s", strings.Join(argv, " "), err, strings.TrimSpace(string(ee.Stderr)))
		}
		return nil, fmt.Errorf("%s: %w", strings.Join(argv, " "), err)
	}
	var groups []Group
	if err := json.Unmarshal(out, &groups); err != nil {
		return nil, fmt.Errorf("listGroups output: %w", err)
	}
	return groups, nil
}
