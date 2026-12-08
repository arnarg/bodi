// Package bot is the conversation entry point (docs/design.md §5): it
// resolves who is talking, routes the conversation to a profile, logs the
// message, and hands it to that conversation's worker, which decides
// whether to answer and runs the agent.
package bot

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/arnarg/bodi/internal/agent"
	"github.com/arnarg/bodi/internal/chat"
	"github.com/arnarg/bodi/internal/config"
	"github.com/arnarg/bodi/internal/domain"
	"github.com/arnarg/bodi/internal/llm"
	"github.com/arnarg/bodi/internal/module"
	"github.com/arnarg/bodi/internal/profile"
	"github.com/arnarg/bodi/internal/rulematch"
	"github.com/arnarg/bodi/internal/store"
)

// NoReply is what a profile with reply policy "auto" answers to stay silent.
const NoReply = "NO_REPLY"

// Bot handles incoming messages.
type Bot struct {
	Transport chat.Transport
	Store     *store.Store
	Router    *profile.Router
	Runner    *agent.Runner
	// Prompters maps module name → prompt contributor.
	Prompters map[string]module.Prompter
	// Reactors maps module name → handler for reactions to its notices.
	Reactors map[string]module.ReactionHandler
	// Readers maps module name → handler for read receipts of its notices.
	Readers map[string]module.ReadHandler
	// Triggerers maps module name → rules that wake the bot for messages
	// nobody addressed to it.
	Triggerers map[string]module.Triggerer
	// Transcriber and TranscribeModel turn voice messages into text
	// (llm.transcribe); either unset leaves them described as a voice
	// message.
	Transcriber     llm.Transcriber
	TranscribeModel string
	// NoticeModel words module notices in a profile's voice (llm.notice_model);
	// empty uses the profile's model.
	NoticeModel string
	BotName     string
	// Aliases are other spellings of BotName that address the bot at the
	// start of a voice message (config bot_aliases).
	Aliases  []string
	Location *time.Location
	Log      *slog.Logger
	Now      func() time.Time

	mu        sync.Mutex
	ctx       context.Context
	workers   map[string]*worker
	notices   chan func() // reaction and read receipt handlers, in order; nil when not serving
	wg        sync.WaitGroup
	unrouted  map[string]bool   // conversations already logged as unrouted
	strangers map[string]bool   // strangers already told we don't talk to them
	limiter   rulematch.Limiter // firings of profile rules
}

type item struct {
	msg    chat.Message
	logID  int64 // row id in the message log
	person domain.Person
	known  bool
	// reactor is set once a trigger reaction (Profile.TriggerReaction) is
	// resolved: msg, person and target are then the message it asks the
	// bot to handle, and logID stays the reaction's.
	reactor *domain.Person
	target  *store.LoggedMessage
	// rule is set when a rule's match, not the message, woke the bot.
	rule *module.Trigger
}

type worker struct {
	conv    chat.Conversation
	profile *profile.Profile
	queue   chan item
}

// Serve receives messages until the transport stops, then lets every
// worker finish what it has queued.
func (b *Bot) Serve(ctx context.Context) error {
	b.mu.Lock()
	b.ctx = ctx
	b.notices = make(chan func(), 64)
	b.wg.Add(1)
	go b.handleNotices(b.notices)
	b.mu.Unlock()
	err := b.Transport.Receive(ctx, b.Handle)
	b.mu.Lock()
	for _, w := range b.workers {
		close(w.queue)
	}
	b.workers = nil
	close(b.notices)
	b.notices = nil
	b.mu.Unlock()
	b.wg.Wait()
	return err
}

// handleNotices runs module handlers for reactions and read receipts one
// at a time, in arrival order, off the receive path: a handler may send a
// message, and phrasing it takes a model call.
func (b *Bot) handleNotices(q chan func()) {
	defer b.wg.Done()
	for f := range q {
		f()
	}
}

// onNotices runs f on the notice handler, or right away when the bot
// isn't serving (tests call Handle directly).
func (b *Bot) onNotices(f func()) {
	b.mu.Lock()
	q := b.notices
	b.mu.Unlock()
	if q == nil {
		f()
		return
	}
	q <- f
}

// Handle implements chat.Handler: resolve, route, log, enqueue.
func (b *Bot) Handle(ctx context.Context, m chat.Message) error {
	person, known, err := b.resolve(ctx, m.Sender)
	if err != nil {
		return err
	}
	if m.Read != nil {
		if known {
			b.onNotices(func() { b.routeRead(ctx, m, person) })
		}
		return nil // receipts belong to no conversation and aren't logged
	}
	var pp *domain.Person
	if known {
		pp = &person
	}
	p := b.Router.Route(m.Conversation, pp)
	if p == nil {
		b.noteUnrouted(m)
		return nil // not bound to a profile: not logged, never answered
	}
	if !known && !p.Strangers {
		b.log().Info("message from unknown sender", "id", m.Sender.ID, "number", m.Sender.Number, "name", m.Sender.Name,
			"conversation", m.Conversation.ID, "profile", p.Name)
		if m.Conversation.Direct {
			return b.refuseStranger(ctx, m)
		}
		// Unknown group members are logged as context but never answered.
	}
	var pid *int64
	if known {
		pid = &person.ID
	}
	// Persist even if we're shutting down: signal-cli has already
	// acknowledged the message to the server.
	logID, fresh, err := b.Store.RecordMessage(context.WithoutCancel(ctx), toRecord(b.Transport.Name(), m, pid, p.Name, displayName(m.Sender, person, known)))
	if err != nil {
		return fmt.Errorf("record message: %w", err)
	}
	if !fresh {
		return nil
	}
	if m.Reaction != nil {
		if !known {
			return nil
		}
		b.onNotices(func() { b.routeReaction(ctx, p, m, person) })
		if p.TriggerReaction != "" && !m.Reaction.Removed && chat.BaseEmoji(m.Reaction.Emoji) == p.TriggerReaction {
			// Resolved by the worker, after messages queued before it.
			b.enqueue(m.Conversation, p, item{msg: m, logID: logID, person: person, known: true})
		}
		return nil // other reactions are context for later runs, not triggers
	}
	if m.Text == "" && len(m.Attachments) == 0 {
		return nil
	}
	if !known && !p.Strangers && !(b.canTranscribe() && hasAudio(m.Attachments)) {
		return nil // context only; voice messages still go to the worker to be transcribed
	}
	b.enqueue(m.Conversation, p, item{msg: m, logID: logID, person: person, known: known})
	return nil
}

func (b *Bot) enqueue(conv chat.Conversation, p *profile.Profile, it item) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.workers == nil {
		b.workers = map[string]*worker{}
	}
	w, ok := b.workers[conv.ID]
	if !ok {
		w = &worker{conv: conv, profile: p, queue: make(chan item, 64)}
		b.workers[conv.ID] = w
		b.wg.Add(1)
		ctx := b.ctx
		if ctx == nil {
			ctx = context.Background()
		}
		go b.work(ctx, w)
	}
	select {
	case w.queue <- it:
	default:
		b.log().Warn("conversation queue full; dropping trigger (the message is still logged)", "conversation", conv.ID)
	}
}

// work processes one conversation's messages in order. Messages that
// arrive while a run is in progress are handled together in the next one.
func (b *Bot) work(ctx context.Context, w *worker) {
	defer b.wg.Done()
	for it := range w.queue {
		batch := []item{it}
	drain:
		for {
			select {
			case more, ok := <-w.queue:
				if !ok {
					break drain
				}
				batch = append(batch, more)
			default:
				break drain
			}
		}
		b.safeProcess(ctx, w, batch)
	}
}

func (b *Bot) safeProcess(ctx context.Context, w *worker, batch []item) {
	defer func() {
		if p := recover(); p != nil {
			b.log().Error("bot: panic while handling a conversation", "conversation", w.conv.ID, "panic", p, "stack", string(debug.Stack()))
		}
	}()
	if err := b.process(ctx, w, batch); err != nil && ctx.Err() == nil {
		b.log().Error("bot: handling failed", "conversation", w.conv.ID, "profile", w.profile.Name, "err", err)
	}
}

func (b *Bot) process(ctx context.Context, w *worker, batch []item) error {
	p := w.profile
	trigger := -1
	for i := range batch {
		it := &batch[i]
		if it.msg.Reaction != nil {
			if b.resolveReaction(ctx, p, it) {
				trigger = i
			}
			continue
		}
		b.transcribeNew(ctx, p, it)
		if !it.known && !p.Strangers {
			continue // logged as context, never answered
		}
		if it.msg.Addressed || p.Reply == config.ReplyAlways || p.Reply == config.ReplyAuto {
			trigger = i
		}
	}
	if trigger < 0 && p.Reply == config.ReplyAddressed {
		// Nobody addressed the bot: a rule's match may still wake it, for
		// the newest message that matches one.
		for i := len(batch) - 1; i >= 0; i-- {
			it := &batch[i]
			if it.msg.Reaction != nil || !it.known {
				continue
			}
			if t, ok := b.matchRules(ctx, p, it); ok {
				it.rule, trigger = &t, i
				break
			}
		}
	}
	if trigger < 0 {
		return nil
	}
	tm := batch[trigger]
	conv := tm.msg.Conversation
	var replyTo *chat.MessageRef
	if tm.reactor != nil || !conv.Direct && trigger < len(batch)-1 || !conv.Direct && len(w.queue) > 0 {
		replyTo = &tm.msg.Ref // the group has moved on, or a reaction asked: quote what we're answering
	}

	if isPing(tm.msg.Text, b.botName()) {
		return b.send(ctx, p, conv, "pong 🏓", replyTo)
	}

	_ = b.Transport.Typing(ctx, conv, true)
	defer func() { _ = b.Transport.Typing(context.WithoutCancel(ctx), conv, false) }()

	env := agent.Env{Profile: p.Name, Conversation: conv, Person: tm.person, Now: b.now(), Location: b.loc()}
	system, err := b.systemPrompt(ctx, p, env, tm)
	if err != nil {
		return err
	}
	history, err := b.history(ctx, p, conv, batch[len(batch)-1].logID, tm.target)
	if err != nil {
		return err
	}
	start := time.Now()
	summary := truncate(firstNonEmpty(tm.msg.Text, attachmentSummary(tm.msg.Attachments)), 200)
	if tm.rule != nil {
		summary = "[" + tm.rule.Ref + "] " + summary
	}
	res, runErr := b.Runner.Run(ctx, agent.Request{
		Model: p.Model, System: system, History: history, Tools: p.Tools, Env: env, MaxSteps: p.MaxSteps,
	})
	if _, err := b.Store.RecordAgentRun(context.WithoutCancel(ctx), store.AgentRun{
		Kind: "chat", Profile: p.Name, ConversationID: conv.ID, Trigger: triggerRef(tm.msg.Ref),
		Model: p.Model, InputSummary: summary, Transcript: res.Transcript,
		TokensIn: res.Usage.TokensIn, TokensOut: res.Usage.TokensOut, Duration: time.Since(start), Err: runErr,
	}); err != nil {
		b.log().Error("record agent run", "err", err)
	}
	if runErr != nil {
		if ctx.Err() != nil {
			return runErr
		}
		msg := "Sorry, something went wrong on my side. Try again in a bit?"
		if errors.Is(runErr, agent.ErrNoModel) {
			msg = "I don't have a language model configured yet, so all I can do is answer \"ping\"."
		}
		if err := b.send(ctx, p, conv, msg, replyTo); err != nil {
			return errors.Join(runErr, err)
		}
		if errors.Is(runErr, agent.ErrNoModel) {
			return nil // expected without a key; logged once at startup
		}
		return runErr
	}
	reply := strings.TrimSpace(res.Reply)
	if reply == "" || reply == NoReply {
		return nil
	}
	return b.send(ctx, p, conv, reply, replyTo)
}

func (b *Bot) send(ctx context.Context, p *profile.Profile, conv chat.Conversation, text string, replyTo *chat.MessageRef) error {
	_, err := b.sendRef(ctx, p, conv, text, replyTo)
	return err
}

// sendRef sends and logs a message. A logging failure after a successful
// send is returned with the ref, so callers know the message went out.
func (b *Bot) sendRef(ctx context.Context, p *profile.Profile, conv chat.Conversation, text string, replyTo *chat.MessageRef) (chat.MessageRef, error) {
	ref, err := b.Transport.Send(ctx, chat.Outgoing{Conversation: conv, Text: text, ReplyTo: replyTo})
	if err != nil {
		return chat.MessageRef{}, fmt.Errorf("send: %w", err)
	}
	self := b.Transport.Self()
	_, _, err = b.Store.RecordMessage(context.WithoutCancel(ctx), store.MessageRecord{
		Transport: b.Transport.Name(), ConversationID: conv.ID, AuthorID: firstNonEmpty(ref.AuthorID, self.ID, b.botName()),
		AuthorName: b.botName(), SentTS: ref.Timestamp, Outgoing: true, Kind: "text", Body: text, Profile: p.Name,
	})
	if err != nil {
		b.log().Error("log sent message", "conversation", conv.ID, "err", err)
	}
	return ref, nil
}

// Post sends text to every group bound to a profile that uses module.
// Direct chats are never posted to unprompted.
func (b *Bot) Post(ctx context.Context, moduleName, text string) error {
	var errs []error
	sent := 0
	for _, p := range b.Router.UsingModule(moduleName) {
		for _, g := range p.Groups {
			if err := b.send(ctx, p, chat.GroupConversation(g), text, nil); err != nil {
				errs = append(errs, err)
			}
			sent++
		}
	}
	if sent == 0 && len(errs) == 0 {
		return fmt.Errorf("module %s is not used by any profile bound to a group", moduleName)
	}
	return errors.Join(errs...)
}

// Notify sends a notice to one conversation on behalf of a person, for
// module. It enforces module.Notifier's rules: the conversation must be
// bound to a profile that uses the module, and the person must have
// written there (so a direct chat is always the person's own). A notice
// with a Phrase is worded in the profile's voice first. The message is
// recorded as a notice, so reactions to it reach the module.
func (b *Bot) Notify(ctx context.Context, moduleName, conversationID string, personID int64, n module.Notice) (module.Sent, error) {
	person, ok, err := b.Store.PersonByID(ctx, personID)
	if err != nil {
		return module.Sent{}, err
	}
	if !ok {
		return module.Sent{}, fmt.Errorf("person %d: %w", personID, module.ErrNotAllowed)
	}
	conv, ok := parseConversation(conversationID)
	if !ok {
		return module.Sent{}, fmt.Errorf("conversation %q: %w", conversationID, module.ErrNotAllowed)
	}
	p := b.Router.Route(conv, &person)
	if p == nil || !slices.Contains(p.Tools.Modules(), moduleName) {
		return module.Sent{}, fmt.Errorf("module %s in %s: %w", moduleName, conversationID, module.ErrNotAllowed)
	}
	spoke, err := b.Store.PersonSpokeIn(ctx, b.Transport.Name(), conv.ID, person.ID)
	if err != nil {
		return module.Sent{}, err
	}
	if !spoke {
		return module.Sent{}, fmt.Errorf("%s has never written in %s: %w", person.Name, conversationID, module.ErrNotAllowed)
	}
	text := b.noticeText(ctx, p, conv, person, moduleName, n)
	ref, err := b.sendRef(ctx, p, conv, text, nil)
	if err != nil {
		return module.Sent{}, err
	}
	// The message is out: a failure from here on must not make the module
	// send it again, so it's logged, not returned.
	id, err := b.Store.RecordNotice(context.WithoutCancel(ctx), b.Transport.Name(), store.Notice{
		ConversationID: conv.ID, SentTS: ref.Timestamp, Module: moduleName, PersonID: person.ID,
	})
	if err != nil {
		b.log().Error("record notice; reactions to it won't reach the module", "module", moduleName, "conversation", conv.ID, "err", err)
		return module.Sent{}, nil
	}
	return module.Sent{NoticeID: id}, nil
}

// routeReaction passes a reaction to the module whose notice it targets,
// if the person reacting is the one the notice was for and the
// conversation's profile still uses the module. Anything else is only
// context for the model.
func (b *Bot) routeReaction(ctx context.Context, p *profile.Profile, m chat.Message, person domain.Person) {
	defer func() {
		if r := recover(); r != nil {
			b.log().Error("bot: panic in reaction handler", "panic", r, "stack", string(debug.Stack()))
		}
	}()
	rx := m.Reaction
	n, ok, err := b.Store.NoticeByRef(ctx, b.Transport.Name(), m.Conversation.ID, rx.Target.Timestamp)
	if err != nil {
		b.log().Error("look up reaction target", "conversation", m.Conversation.ID, "err", err)
		return
	}
	if !ok || n.PersonID != person.ID || !slices.Contains(p.Tools.Modules(), n.Module) {
		return
	}
	h := b.Reactors[n.Module]
	if h == nil {
		return
	}
	if err := h.OnReaction(ctx, module.Reaction{NoticeID: n.ID, Person: person, Emoji: rx.Emoji, Removed: rx.Removed}); err != nil {
		b.log().Error("reaction handler failed", "module", n.Module, "notice", n.ID, "err", err)
	}
}

// routeRead passes a read receipt to the modules whose notices it covers,
// under the same rules as reactions: the reader is the person the notice
// was for, and its conversation's profile still uses the module.
func (b *Bot) routeRead(ctx context.Context, m chat.Message, person domain.Person) {
	defer func() {
		if r := recover(); r != nil {
			b.log().Error("bot: panic in read receipt handler", "panic", r, "stack", string(debug.Stack()))
		}
	}()
	for _, ts := range m.Read.Timestamps {
		notices, err := b.Store.NoticesBySentTS(ctx, b.Transport.Name(), person.ID, ts)
		if err != nil {
			b.log().Error("look up read notice", "err", err)
			return
		}
		for _, n := range notices {
			h := b.Readers[n.Module]
			conv, ok := parseConversation(n.ConversationID)
			if h == nil || !ok {
				continue
			}
			if p := b.Router.Route(conv, &person); p == nil || !slices.Contains(p.Tools.Modules(), n.Module) {
				continue
			}
			if err := h.OnRead(ctx, module.Read{NoticeID: n.ID, Person: person, At: b.now()}); err != nil {
				b.log().Error("read receipt handler failed", "module", n.Module, "notice", n.ID, "err", err)
			}
		}
	}
}

// resolveReaction turns a trigger reaction into the message it asks the
// bot to handle, answered as if it had @-mentioned the bot on behalf of its
// author (or of the person reacting, when the author isn't a household
// member). It reports false when there's nothing to answer: a message that
// isn't logged, one of the bot's own, or one a run has already answered.
func (b *Bot) resolveReaction(ctx context.Context, p *profile.Profile, it *item) bool {
	conv, target := it.msg.Conversation, it.msg.Reaction.Target
	t, ok, err := b.Store.MessageByRef(ctx, b.Transport.Name(), conv.ID, target.AuthorID, target.Timestamp)
	if err != nil {
		b.log().Error("look up reaction target", "conversation", conv.ID, "err", err)
		return false
	}
	if !ok || t.Outgoing || t.Kind == "reaction" {
		return false
	}
	ref := chat.MessageRef{AuthorID: t.AuthorID, Timestamp: t.SentTS}
	answered, err := b.Store.ChatRunAnswered(ctx, conv.ID, triggerRef(ref))
	if err != nil {
		b.log().Error("check whether a message was answered", "conversation", conv.ID, "err", err)
		return false
	}
	if answered {
		return false
	}
	reactor, author := it.person, it.person
	if t.PersonID != 0 && t.PersonID != reactor.ID {
		pp, ok, err := b.Store.PersonByID(ctx, t.PersonID)
		if err != nil {
			b.log().Error("look up message author", "conversation", conv.ID, "err", err)
			return false
		}
		if ok {
			author = pp
		}
	}
	b.transcribeAll(ctx, p, conv, &t) // so the prompt can quote what it said
	it.reactor, it.target, it.person = &reactor, &t, author
	it.msg = chat.Message{
		Conversation: conv, Sender: chat.Sender{ID: t.AuthorID, Name: t.AuthorName}, Ref: ref,
		Text: t.Body, Attachments: t.Attachments, Addressed: true,
	}
	return true
}

// matchRules reports the first rule whose match matches its message: the
// profile's own rules, then those of modules the profile uses. A rule
// that has fired its per_hour already this hour is skipped.
func (b *Bot) matchRules(ctx context.Context, p *profile.Profile, it *item) (module.Trigger, bool) {
	msg := rulematch.Message{Text: it.msg.Text, Attachments: it.msg.Attachments}
	for i, r := range p.Rules {
		if r.Match == nil || r.From != "" && !strings.EqualFold(r.From, it.person.Name) || !r.Match.Match(msg) {
			continue
		}
		ref := profile.RuleRef(i)
		if ok, report := b.limiter.Allow(p.Name+"/"+ref, r.PerHour, b.now()); !ok {
			if report {
				b.log().Warn("rule fired too often; ignoring its matches for now", "profile", p.Name, "rule", ref, "per_hour", r.PerHour)
			}
			continue
		}
		return module.Trigger{Ref: ref, Text: r.Text}, true
	}
	for _, name := range p.Tools.Modules() {
		t := b.Triggerers[name]
		if t == nil {
			continue
		}
		if tr, ok := t.Trigger(ctx, it.person, it.msg); ok {
			return tr, true
		}
	}
	return module.Trigger{}, false
}

// triggerRef is how agent runs record the message they answer.
func triggerRef(r chat.MessageRef) string { return fmt.Sprintf("%s@%d", r.AuthorID, r.Timestamp) }

// parseConversation turns a conversation id back into a conversation.
func parseConversation(id string) (chat.Conversation, bool) {
	if g, ok := strings.CutPrefix(id, chat.GroupPrefix); ok {
		return chat.GroupConversation(g), true
	}
	if peer, ok := strings.CutPrefix(id, chat.DirectPrefix); ok {
		return chat.DirectConversation(peer), true
	}
	return chat.Conversation{}, false
}

func (b *Bot) refuseStranger(ctx context.Context, m chat.Message) error {
	b.mu.Lock()
	if b.strangers == nil {
		b.strangers = map[string]bool{}
	}
	told := b.strangers[m.Sender.ID]
	b.strangers[m.Sender.ID] = true
	b.mu.Unlock()
	if told {
		return nil
	}
	_, err := b.Transport.Send(ctx, chat.Outgoing{Conversation: m.Conversation,
		Text: "Hi! I only talk to members of my household. Ask someone at home to add you."})
	return err
}

func (b *Bot) noteUnrouted(m chat.Message) {
	b.mu.Lock()
	if b.unrouted == nil {
		b.unrouted = map[string]bool{}
	}
	seen := b.unrouted[m.Conversation.ID]
	b.unrouted[m.Conversation.ID] = true
	b.mu.Unlock()
	if !seen {
		// Logged once so new group ids can be found and bound in config.
		b.log().Info("ignoring conversation not bound to any profile", "conversation", m.Conversation.ID,
			"title", m.Conversation.Title, "from", m.Sender.Name)
	}
}

func (b *Bot) resolve(ctx context.Context, s chat.Sender) (domain.Person, bool, error) {
	for _, id := range []string{s.ID, s.Number} {
		if id == "" {
			continue
		}
		p, ok, err := b.Store.PersonByChatID(ctx, id)
		if err != nil || ok {
			return p, ok, err
		}
	}
	if s.NameIsIdentity && s.Name != "" {
		return b.Store.PersonByName(ctx, s.Name)
	}
	return domain.Person{}, false, nil
}

func isPing(text, botName string) bool {
	t := strings.ToLower(strings.TrimSpace(text))
	t = strings.TrimSpace(strings.TrimPrefix(t, "@"+strings.ToLower(botName)))
	return strings.Trim(t, " !?.") == "ping"
}

func toRecord(transport string, m chat.Message, pid *int64, profileName, author string) store.MessageRecord {
	r := store.MessageRecord{
		Transport: transport, ConversationID: m.Conversation.ID, AuthorID: m.Ref.AuthorID, AuthorName: author,
		SentTS: m.Ref.Timestamp, PersonID: pid, Kind: "text", Body: m.Text, MentionsBot: m.Addressed, Profile: profileName,
	}
	if r.AuthorID == "" {
		r.AuthorID = m.Sender.ID
	}
	if m.ReplyTo != nil {
		r.ReplyToAuthor, r.ReplyToTS = m.ReplyTo.AuthorID, m.ReplyTo.Timestamp
	}
	if m.Reaction != nil {
		r.Kind = "reaction"
		r.ReactionEmoji, r.ReactionRemoved = m.Reaction.Emoji, m.Reaction.Removed
		r.ReactionTargetAuthor, r.ReactionTargetTS = m.Reaction.Target.AuthorID, m.Reaction.Target.Timestamp
	} else if m.Text == "" && len(m.Attachments) > 0 {
		r.Kind = "attachment"
	}
	if len(m.Attachments) > 0 {
		r.Attachments = m.Attachments
	}
	return r
}

func attachmentSummary(atts []chat.Attachment) string {
	if len(atts) == 0 {
		return ""
	}
	return fmt.Sprintf("[%d attachment(s)]", len(atts))
}

func displayName(s chat.Sender, p domain.Person, known bool) string {
	if known {
		return p.Name
	}
	return firstNonEmpty(s.Name, s.Number, "someone")
}

func (b *Bot) botName() string {
	if b.BotName != "" {
		return b.BotName
	}
	return "bodi"
}

func (b *Bot) now() time.Time {
	if b.Now != nil {
		return b.Now()
	}
	return time.Now()
}

func (b *Bot) loc() *time.Location {
	if b.Location != nil {
		return b.Location
	}
	return time.Local
}

func (b *Bot) log() *slog.Logger {
	if b.Log != nil {
		return b.Log
	}
	return slog.Default()
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + "…"
}
