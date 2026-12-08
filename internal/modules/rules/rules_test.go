package rules

import (
	"context"
	"encoding/json"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/arnarg/bodi/internal/agent"
	"github.com/arnarg/bodi/internal/chat"
	"github.com/arnarg/bodi/internal/config"
	"github.com/arnarg/bodi/internal/database"
	"github.com/arnarg/bodi/internal/domain"
	"github.com/arnarg/bodi/internal/module"
	"github.com/arnarg/bodi/internal/rulematch"
	"github.com/arnarg/bodi/internal/store"
)

var reykjavik, _ = time.LoadLocation("Atlantic/Reykjavik")

type notice struct {
	conv   string
	person int64
	text   string
}

type harness struct {
	st      *store.Store
	m       *Module
	arnar   domain.Person
	ally    domain.Person
	leo     domain.Person
	group   chat.Conversation
	now     time.Time
	sentTS  int64
	notices []notice
	failing error // returned by Notify when set
}

func newHarness(t *testing.T, section string) *harness {
	t.Helper()
	ctx := context.Background()
	db, err := database.Open(filepath.Join(t.TempDir(), "r.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := database.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	st := store.New(db)
	members := []config.Member{
		{Name: "Arnar", Role: "adult", ChatID: "u-arnar"},
		{Name: "Ally", Role: "adult", ChatID: "u-ally"},
		{Name: "Leo", Role: "child", ChatID: "u-leo"},
	}
	if err := st.SeedHousehold(ctx, config.Household{Members: members}); err != nil {
		t.Fatal(err)
	}
	h := &harness{st: st, group: chat.GroupConversation("family"),
		now: time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC), sentTS: time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC).UnixMilli()}
	st.SetClock(func() time.Time { return h.now })
	var node yaml.Node
	if section != "" {
		if err := yaml.Unmarshal([]byte(section), &node); err != nil {
			t.Fatal(err)
		}
		node = *node.Content[0]
	}
	cfg := &config.Config{Chat: config.Chat{Transport: "console"}, Household: config.Household{Members: members}, Profiles: []config.Profile{{
		Name: "family", Tools: []string{"rules.*"},
		Rules: []config.Rule{
			{Text: "Keep it short."},
			{Text: "Offer to import recipe links.", Match: &config.RuleMatch{Spec: rulematch.Spec{LinkHosts: []string{"allrecipes.com"}}}},
		},
	}}}
	notify := func(_ context.Context, conv string, person int64, n module.Notice) (module.Sent, error) {
		if h.failing != nil {
			return module.Sent{}, h.failing
		}
		h.notices = append(h.notices, notice{conv, person, n.Text})
		return module.Sent{NoticeID: int64(100 + len(h.notices))}, nil
	}
	mod, err := New(ctx, module.Deps{Config: cfg, DB: db, Store: st, Location: reykjavik, Log: slog.New(slog.DiscardHandler), Notify: notify}, &node)
	if err != nil {
		t.Fatal(err)
	}
	h.m = mod.(*Module)
	h.m.now = func() time.Time { return h.now }
	h.arnar, _, _ = st.PersonByName(ctx, "Arnar")
	h.ally, _, _ = st.PersonByName(ctx, "Ally")
	h.leo, _, _ = st.PersonByName(ctx, "Leo")
	return h
}

func (h *harness) env(p domain.Person) agent.Env {
	return agent.Env{Profile: "family", Conversation: h.group, Person: p, Now: h.now, Location: reykjavik}
}

func (h *harness) dm(p domain.Person) agent.Env {
	return agent.Env{Profile: "family", Conversation: chat.DirectConversation("u-" + strings.ToLower(p.Name)), Person: p, Now: h.now, Location: reykjavik}
}

func (h *harness) call(t *testing.T, env agent.Env, tool, args string) (string, error) {
	t.Helper()
	for _, tl := range h.m.Tools() {
		if tl.Name == "rules."+tool {
			return tl.Run(context.Background(), env, json.RawMessage(args))
		}
	}
	t.Fatalf("no tool %s", tool)
	return "", nil
}

func (h *harness) must(t *testing.T, env agent.Env, tool, args string) string {
	t.Helper()
	out, err := h.call(t, env, tool, args)
	if err != nil {
		t.Fatalf("%s %s: %v", tool, args, err)
	}
	return out
}

func (h *harness) mustFail(t *testing.T, env agent.Env, tool, args, want string) {
	t.Helper()
	_, err := h.call(t, env, tool, args)
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("%s %s: err = %v, want %q", tool, args, err, want)
	}
}

// log records an incoming message in the group.
func (h *harness) log(t *testing.T, p domain.Person, body string) {
	t.Helper()
	h.sentTS += 60_000
	_, _, err := h.st.RecordMessage(context.Background(), store.MessageRecord{Transport: "console", ConversationID: h.group.ID,
		AuthorID: "u-" + strings.ToLower(p.Name), AuthorName: p.Name, PersonID: &p.ID, SentTS: h.sentTS, Kind: "text", Body: body, Profile: "family"})
	if err != nil {
		t.Fatal(err)
	}
}

func (h *harness) react(t *testing.T, p domain.Person, noticeID int64, emoji string) {
	t.Helper()
	if err := h.m.OnReaction(context.Background(), module.Reaction{NoticeID: noticeID, Person: p, Emoji: emoji}); err != nil {
		t.Fatal(err)
	}
}

func (h *harness) trigger(p domain.Person, text string) (module.Trigger, bool) {
	return h.m.Trigger(context.Background(), p, chat.Message{Conversation: h.group, Text: text})
}

const insta = `{"text":"When Arnar sends an Instagram link, import it into norish.","match":{"link_hosts":["https://www.instagram.com/reel","instagr.am"]}}`

func TestAddConfirmAndTrigger(t *testing.T) {
	h := newHarness(t, "")
	h.log(t, h.arnar, "look https://www.instagram.com/reel/abc")
	h.log(t, h.ally, "dinner at 7?")
	out := h.must(t, h.env(h.arnar), "add", insta)
	if !strings.Contains(out, "Rule 1 is waiting for Arnar") {
		t.Errorf("add = %q", out)
	}
	if len(h.notices) != 1 {
		t.Fatalf("notices = %+v", h.notices)
	}
	n := h.notices[0]
	for _, want := range []string{
		"New rule for this chat (1): When Arnar sends an Instagram link",
		"Wakes me for: links to instagram.com or instagr.am from Arnar (1 in the last 30 days), at most 20 times an hour.",
		"React 👍",
	} {
		if !strings.Contains(n.text, want) {
			t.Errorf("confirmation lacks %q:\n%s", want, n.text)
		}
	}
	if n.conv != h.group.ID || n.person != h.arnar.ID {
		t.Errorf("notice went to %s/%d", n.conv, n.person)
	}

	// Pending: shown as such, never triggers.
	p, _ := h.m.Prompt(context.Background(), h.env(h.ally))
	if !strings.Contains(p, "No rules have been added") || !strings.Contains(p, "not in force yet:\n  - 1 (Arnar, 7 Dec 2026; wakes you for links to instagram.com or instagr.am from Arnar, at most 20/hour): When Arnar") {
		t.Errorf("pending prompt:\n%s", p)
	}
	if _, ok := h.trigger(h.arnar, "https://instagram.com/p/x"); ok {
		t.Fatal("a pending rule triggered")
	}

	// Only the author's 👍 confirms it.
	h.react(t, h.ally, 101, "👍")
	if _, ok := h.trigger(h.arnar, "https://instagram.com/p/x"); ok {
		t.Fatal("someone else's 👍 confirmed it")
	}
	h.react(t, h.arnar, 101, "👍🏽")
	tr, ok := h.trigger(h.arnar, "https://instagram.com/p/x")
	if !ok || tr.Ref != "rule 1" || !strings.HasPrefix(tr.Text, "When Arnar sends") {
		t.Fatalf("trigger = %+v, %v", tr, ok)
	}
	if _, ok := h.trigger(h.ally, "https://instagram.com/p/x"); ok {
		t.Error("from: me matched someone else")
	}
	if _, ok := h.trigger(h.arnar, "no link here"); ok {
		t.Error("matched a message without a link")
	}
	if _, ok := h.m.Trigger(context.Background(), h.arnar, chat.Message{Conversation: chat.GroupConversation("other"), Text: "https://instagram.com/p/x"}); ok {
		t.Error("matched in another conversation")
	}

	p, _ = h.m.Prompt(context.Background(), h.env(h.ally))
	if !strings.Contains(p, "Rules added in this chat") || !strings.Contains(p, "  - 1 (Arnar") || strings.Contains(p, "not in force") {
		t.Errorf("active prompt:\n%s", p)
	}
	list := h.must(t, h.env(h.ally), "list", `{}`)
	for _, want := range []string{`"ref": "house rule 2"`, `"wakes_for": "links to allrecipes.com from anyone"`, `"status": "active"`, `"fired": 1`, `"added_by": "Arnar"`} {
		if !strings.Contains(list, want) {
			t.Errorf("list lacks %s:\n%s", want, list)
		}
	}
}

func TestDecline(t *testing.T) {
	h := newHarness(t, "")
	h.must(t, h.env(h.arnar), "add", `{"text":"Answer in Icelandic here."}`)
	if !strings.Contains(h.notices[0].text, "New rule for this chat (1): Answer in Icelandic here.\nReact 👍") {
		t.Errorf("confirmation:\n%s", h.notices[0].text)
	}
	h.react(t, h.arnar, 101, "🎉") // not an answer
	h.react(t, h.arnar, 101, "👎")
	if out := h.must(t, h.env(h.arnar), "list", `{}`); strings.Contains(out, "Icelandic") {
		t.Errorf("declined rule still listed:\n%s", out)
	}
}

func TestAddRefusals(t *testing.T) {
	h := newHarness(t, "max_per_conversation: 2\nmax_per_hour: 30")
	h.mustFail(t, h.env(h.leo), "add", `{"text":"Tell jokes"}`, "only adults")
	h.mustFail(t, h.dm(h.arnar), "add", insta, "direct chat")
	h.mustFail(t, h.env(h.arnar), "add", `{"text":"x","per_hour":5}`, "only applies to a rule with a match")
	h.mustFail(t, h.env(h.arnar), "add", `{"text":"x","match":{"attachment":"image"},"per_hour":31}`, "per_hour must be 1..30")
	h.mustFail(t, h.env(h.arnar), "add", `{"text":"x","match":{"from":"Ally","attachment":"image"}}`, "want me or anyone")
	h.mustFail(t, h.env(h.arnar), "add", `{"text":"x","match":{"links":["a.com"]}}`, "unknown field")
	h.mustFail(t, h.env(h.arnar), "add", `{"text":"x","match":{}}`, "at least one of")
	h.mustFail(t, h.env(h.arnar), "add", `{"text":""}`, "1..500")
	h.failing = module.ErrNotAllowed
	h.mustFail(t, h.env(h.arnar), "add", `{"text":"x"}`, "couldn't send the confirmation")
	h.failing = nil
	if out := h.must(t, h.env(h.arnar), "list", `{}`); strings.Contains(out, `"id"`) {
		t.Errorf("a rule whose confirmation failed was kept:\n%s", out)
	}
	h.must(t, h.dm(h.arnar), "add", `{"text":"Call me boss."}`) // no match: fine in a DM
	h.must(t, h.env(h.arnar), "add", `{"text":"one"}`)
	h.must(t, h.env(h.ally), "add", `{"text":"two"}`)
	h.mustFail(t, h.env(h.arnar), "add", `{"text":"three"}`, "already has 2 rules")
}

func TestTooBroad(t *testing.T) {
	h := newHarness(t, "")
	for range 10 {
		h.log(t, h.arnar, "photo dump https://instagram.com/p/x")
	}
	for range 10 {
		h.log(t, h.ally, "ok")
	}
	h.mustFail(t, h.env(h.arnar), "add", insta, "too broad: it would have woken you for 10 of the last 20 messages")
	// From someone else, the same matcher is narrow enough.
	h.must(t, h.env(h.ally), "add", `{"text":"When Ally posts Instagram links, say nice.","match":{"link_hosts":["instagram.com"]}}`)
	// Messages older than 30 days don't count.
	h.now = h.now.Add(40 * 24 * time.Hour)
	h.must(t, h.env(h.arnar), "add", insta)
}

func TestAnyoneNeedsAnAdult(t *testing.T) {
	h := newHarness(t, "who_can_add: anyone")
	h.mustFail(t, h.env(h.leo), "add", `{"text":"x","match":{"from":"anyone","attachment":"image"}}`, "only adults")
	h.must(t, h.env(h.leo), "add", `{"text":"When Leo sends a photo, say wow.","match":{"attachment":"image"}}`)
	h.must(t, h.env(h.arnar), "add", `{"text":"Describe every photo.","match":{"from":"anyone","attachment":"image"}}`)
	h.react(t, h.arnar, 102, "👍")
	tr, ok := h.m.Trigger(context.Background(), h.ally, chat.Message{Conversation: h.group, Attachments: []chat.Attachment{{ContentType: "image/png"}}})
	if !ok || tr.Ref != "rule 2" {
		t.Fatalf("trigger = %+v, %v", tr, ok)
	}
}

func TestLimitAndRemove(t *testing.T) {
	h := newHarness(t, "per_hour: 2")
	h.must(t, h.env(h.arnar), "add", insta)
	h.mustFail(t, h.env(h.arnar), "set_limit", `{"id":1,"per_hour":5}`, "isn't confirmed yet")
	h.react(t, h.arnar, 101, "👍")
	link := "https://instagram.com/p/x"
	for i := range 2 {
		if _, ok := h.trigger(h.arnar, link); !ok {
			t.Fatalf("firing %d refused", i)
		}
	}
	if _, ok := h.trigger(h.arnar, link); ok {
		t.Fatal("per_hour not enforced")
	}
	h.mustFail(t, h.env(h.leo), "set_limit", `{"id":1,"per_hour":5}`, "only an adult or whoever added it")
	h.mustFail(t, h.env(h.arnar), "set_limit", `{"id":1,"per_hour":61}`, "per_hour must be 1..60")
	h.mustFail(t, h.env(h.arnar), "set_limit", `{"id":9,"per_hour":5}`, "no rule 9")
	if out := h.must(t, h.env(h.ally), "set_limit", `{"id":1,"per_hour":3}`); out != "rule 1 may now wake you at most 3 times an hour" {
		t.Errorf("set_limit = %q", out)
	}
	if _, ok := h.trigger(h.arnar, link); !ok {
		t.Fatal("a raised limit should allow one more this hour")
	}
	h.now = h.now.Add(61 * time.Minute)
	if _, ok := h.trigger(h.arnar, link); !ok {
		t.Fatal("the window should have moved on")
	}
	if p, _ := h.m.Prompt(context.Background(), h.env(h.arnar)); !strings.Contains(p, "at most 3/hour") {
		t.Errorf("prompt:\n%s", p)
	}

	h.mustFail(t, h.env(h.leo), "remove", `{"id":1}`, "only an adult")
	h.must(t, h.env(h.ally), "remove", `{"id":1}`)
	if _, ok := h.trigger(h.arnar, link); ok {
		t.Fatal("a removed rule triggered")
	}
}

func TestExpire(t *testing.T) {
	h := newHarness(t, "")
	h.must(t, h.env(h.arnar), "add", `{"text":"old"}`)
	h.now = h.now.Add(23 * time.Hour)
	h.must(t, h.env(h.arnar), "add", `{"text":"new"}`)
	h.now = h.now.Add(2 * time.Hour)
	if err := h.m.Expire(context.Background()); err != nil {
		t.Fatal(err)
	}
	out := h.must(t, h.env(h.arnar), "list", `{}`)
	if strings.Contains(out, `"old"`) || !strings.Contains(out, `"new"`) {
		t.Errorf("list after expiry:\n%s", out)
	}
	// A late 👍 to an expired rule does nothing.
	h.react(t, h.arnar, 101, "👍")
}

func TestNoConfirm(t *testing.T) {
	h := newHarness(t, "confirm: false")
	out := h.must(t, h.env(h.arnar), "add", insta)
	if !strings.Contains(out, "Added rule 1; it's in force now") || len(h.notices) != 0 {
		t.Fatalf("add = %q, notices = %v", out, h.notices)
	}
	if _, ok := h.trigger(h.arnar, "https://instagr.am/p/x"); !ok {
		t.Fatal("an unconfirmed-by-config rule should trigger at once")
	}
}

func TestConfigValidation(t *testing.T) {
	for section, want := range map[string]string{
		"who_can_add: kids":            "who_can_add",
		"per_hour: 100":                "per_hour must be 1..max_per_hour",
		"max_per_conversation: 0":      "max_per_conversation",
		"unknown: 1":                   "unknown",
		"per_hour: 5\nmax_per_hour: 0": "max_per_hour",
	} {
		var node yaml.Node
		_ = yaml.Unmarshal([]byte(section), &node)
		_, err := New(context.Background(), module.Deps{}, node.Content[0])
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v", section, err)
		}
	}
}
