package bot

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/arnarg/bodi/internal/chat"
	"github.com/arnarg/bodi/internal/config"
	"github.com/arnarg/bodi/internal/llm"
	"github.com/arnarg/bodi/internal/llm/fake"
	"github.com/arnarg/bodi/internal/module"
)

func TestNotifyPhrasesInTheProfileVoice(t *testing.T) {
	ctx := context.Background()
	tr := &scripted{}
	var calls []string // model ids
	var system, user string
	answer := func() (*llm.Response, error) {
		return &llm.Response{Content: ` "Bins tonight, Arnar, old sport!" `}, nil
	}
	model := &fake.Model{Func: func(model string, msgs []llm.Message, tools []llm.ToolSchema) (*llm.Response, error) {
		calls = append(calls, model)
		if len(tools) != 0 {
			t.Error("phrasing offered tools")
		}
		system, user = msgs[0].Content, msgs[len(msgs)-1].Content
		return answer()
	}}
	b := newBot(t, tr, model, config.Profile{Name: "family", Conversations: []string{"group:g1"}, Tools: []string{"x.*"},
		Prompt: "You are Jeeves, a cheerful butler.", Model: "big", Rules: []config.Rule{{Text: "Speak Icelandic."}}})
	b.NoticeModel = "small"
	g := chat.GroupConversation("g1")
	arnar, _, _ := b.Store.PersonByName(ctx, "Arnar")
	if err := b.Handle(ctx, msg(g, "u-arnar", 1, "what's on tonight", false)); err != nil {
		t.Fatal(err)
	}
	n := module.Notice{Text: "⏰ Arnar: bins", Phrase: "Remind Arnar of: bins.", Prefix: "⏰ ", Suffix: "\n(👍 when it's done)"}
	if _, err := b.Notify(ctx, "x", g.ID, arnar.ID, n); err != nil {
		t.Fatal(err)
	}
	if got := tr.sent[0].Text; got != "⏰ Bins tonight, Arnar, old sport!\n(👍 when it's done)" {
		t.Fatalf("sent %q", got)
	}
	if len(calls) != 1 || calls[0] != "small" || user != n.Phrase {
		t.Fatalf("calls %v, asked %q", calls, user)
	}
	for _, want := range []string{"You are Jeeves", "Speak Icelandic.", "for Arnar, so name them", "Arnar: what's on tonight", "Reply with only the message"} {
		if !strings.Contains(system, want) {
			t.Errorf("system prompt lacks %q:\n%s", want, system)
		}
	}
	// The phrased text is what's logged, so later runs see what was said.
	var logged int
	_ = b.Store.DB().QueryRow(`SELECT COUNT(*) FROM messages WHERE direction = 'out' AND body LIKE '⏰ Bins tonight%'`).Scan(&logged)
	var runs int
	_ = b.Store.DB().QueryRow(`SELECT COUNT(*) FROM agent_runs WHERE kind = 'notice' AND model = 'small' AND outcome = 'ok'`).Scan(&runs)
	if logged != 1 || runs != 1 {
		t.Fatalf("logged %d, runs %d", logged, runs)
	}

	// The model failing, or answering nothing usable: the plain text goes.
	for _, a := range []func() (*llm.Response, error){
		func() (*llm.Response, error) { return nil, errors.New("rate limited") },
		func() (*llm.Response, error) { return &llm.Response{Content: NoReply}, nil },
		func() (*llm.Response, error) { return &llm.Response{Content: strings.Repeat("blah ", 100)}, nil },
	} {
		answer = a
		if _, err := b.Notify(ctx, "x", g.ID, arnar.ID, n); err != nil {
			t.Fatal(err)
		}
		if got := tr.sent[len(tr.sent)-1].Text; got != n.Text {
			t.Fatalf("sent %q", got)
		}
	}
	// No Phrase: no model call.
	calls = nil
	if _, err := b.Notify(ctx, "x", g.ID, arnar.ID, module.Notice{Text: "plain"}); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 0 || tr.sent[len(tr.sent)-1].Text != "plain" {
		t.Fatalf("calls %v, sent %q", calls, tr.sent[len(tr.sent)-1].Text)
	}
}

// slowReactor blocks until released, like a handler sending a phrased
// message.
type slowReactor struct {
	release chan struct{}
	got     []module.Reaction
	waited  bool
}

func (r *slowReactor) OnReaction(_ context.Context, rx module.Reaction) error {
	select {
	case <-r.release:
	case <-time.After(5 * time.Second):
		r.waited = true
	}
	r.got = append(r.got, rx)
	return nil
}

func TestSlowReactionHandlersDontHoldUpMessages(t *testing.T) {
	ctx := context.Background()
	g := chat.GroupConversation("g1")
	tr := &scripted{}
	x := &slowReactor{release: make(chan struct{})}
	model := &fake.Model{Func: func(string, []llm.Message, []llm.ToolSchema) (*llm.Response, error) {
		close(x.release) // the message got through while the handler waits
		return &llm.Response{Content: "hi!"}, nil
	}}
	b := newBot(t, tr, model, config.Profile{Name: "family", Conversations: []string{"group:g1"}, Tools: []string{"x.*"}})
	b.Reactors = map[string]module.ReactionHandler{"x": x}
	arnar, _, _ := b.Store.PersonByName(ctx, "Arnar")
	if err := b.Handle(ctx, msg(g, "u-arnar", 1, "hi", false)); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Notify(ctx, "x", g.ID, arnar.ID, module.Notice{Text: "⏰ Arnar: bins"}); err != nil { // ts 1001
		t.Fatal(err)
	}
	rx := msg(g, "u-arnar", 2, "", false)
	rx.Reaction = &chat.Reaction{Emoji: "😴", Target: chat.MessageRef{AuthorID: "bot", Timestamp: 1001}}
	tr.msgs = []chat.Message{rx, msg(g, "u-arnar", 3, "@bodi hello", true)}
	if err := b.Serve(ctx); err != nil {
		t.Fatal(err)
	}
	if x.waited || len(x.got) != 1 {
		t.Fatalf("waited %v, got %+v", x.waited, x.got)
	}
}

func TestPhrasingSeesEarlierNoticesHoweverMuchWasSaidSince(t *testing.T) {
	ctx := context.Background()
	tr := &scripted{}
	var system string
	model := &fake.Model{Func: func(_ string, msgs []llm.Message, _ []llm.ToolSchema) (*llm.Response, error) {
		system = msgs[0].Content
		return &llm.Response{Content: "Bread, Arnar! Still waiting."}, nil
	}}
	b := newBot(t, tr, model, config.Profile{Name: "family", Conversations: []string{"group:g1"}, Tools: []string{"x.*", "z.*"}})
	g := chat.GroupConversation("g1")
	arnar, _, _ := b.Store.PersonByName(ctx, "Arnar")
	ally, _, _ := b.Store.PersonByName(ctx, "Ally")
	for i, from := range []string{"u-arnar", "u-ally"} {
		if err := b.Handle(ctx, msg(g, from, int64(i+1), "hi", false)); err != nil {
			t.Fatal(err)
		}
	}
	notify := func(mod string, person int64, n module.Notice) int64 {
		t.Helper()
		sent, err := b.Notify(ctx, mod, g.ID, person, n)
		if err != nil {
			t.Fatal(err)
		}
		return sent.NoticeID
	}
	first := notify("x", arnar.ID, module.Notice{Text: "⏰ Arnar: bake bread"})
	allys := notify("x", ally.ID, module.Notice{Text: "⏰ Ally: walk the dog"})
	others := notify("z", arnar.ID, module.Notice{Text: "z: something else"})
	for i := range 8 { // the group talks on: the reminder is out of the recent window
		if err := b.Handle(ctx, msg(g, "u-ally", int64(10+i), "chatter", false)); err != nil {
			t.Fatal(err)
		}
	}
	n := module.Notice{Text: "⏰ Arnar, still to do: bake bread", Phrase: "Nudge Arnar again.", Prefix: "⏰ "}
	n.Earlier = []int64{first, allys, others, 9999}
	nudge := notify("x", arnar.ID, n)
	if !strings.Contains(system, "What you already sent about this, oldest first:\n  - ") || !strings.Contains(system, ": ⏰ Arnar: bake bread\n") {
		t.Fatalf("system prompt lacks the reminder:\n%s", system)
	}
	// Only the module's own notices to the same person.
	if strings.Contains(system, "walk the dog") || strings.Contains(system, "something else") {
		t.Fatalf("system prompt shows other notices:\n%s", system)
	}

	// An earlier notice that's also among the latest messages is listed once.
	n.Earlier = []int64{first, nudge}
	notify("x", arnar.ID, n)
	if c := strings.Count(system, "Bread, Arnar! Still waiting."); c != 1 {
		t.Fatalf("the last nudge is shown %d times:\n%s", c, system)
	}
}

// A repeating reminder's next occurrence has no earlier notices, but the
// chat still shows the last one: the model must see it's dated and done,
// not a message still waiting on an answer.
func TestPhrasingSeesTimesAndReactions(t *testing.T) {
	ctx := context.Background()
	tr := &scripted{}
	var system string
	model := &fake.Model{Func: func(_ string, msgs []llm.Message, _ []llm.ToolSchema) (*llm.Response, error) {
		system = msgs[0].Content
		return &llm.Response{Content: "Medicine time for Findus."}, nil
	}}
	b := newBot(t, tr, model, config.Profile{Name: "family", Conversations: []string{"group:g1"}, Tools: []string{"x.*"}})
	g := chat.GroupConversation("g1")
	arnar, _, _ := b.Store.PersonByName(ctx, "Arnar")
	if err := b.Handle(ctx, msg(g, "u-arnar", 1, "hi", false)); err != nil {
		t.Fatal(err)
	}
	n := module.Notice{Text: "⏰ Arnar: Findus medicine", Phrase: "Remind Arnar of: Findus medicine.", Prefix: "⏰ "}
	if _, err := b.Notify(ctx, "x", g.ID, arnar.ID, n); err != nil { // ts 1001
		t.Fatal(err)
	}
	rx := msg(g, "u-arnar", 2, "", false)
	rx.Reaction = &chat.Reaction{Emoji: "👍", Target: chat.MessageRef{AuthorID: "bot", Timestamp: 1001}}
	tr.msgs = []chat.Message{rx}
	if err := b.Serve(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Notify(ctx, "x", g.ID, arnar.ID, n); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`You: ⏰ Medicine time for Findus.`,
		`[Arnar reacted 👍 to your message "⏰ Medicine time for Findus."]`,
		"If nothing is listed, this is the first message about it this time",
	} {
		if !strings.Contains(system, want) {
			t.Errorf("system prompt lacks %q:\n%s", want, system)
		}
	}
	if strings.Contains(system, "What you already sent about this") {
		t.Errorf("a fresh notice lists earlier ones:\n%s", system)
	}
}
