package reminders

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/arnarg/bodi/internal/agent"
	"github.com/arnarg/bodi/internal/chat"
	"github.com/arnarg/bodi/internal/config"
	"github.com/arnarg/bodi/internal/database"
	"github.com/arnarg/bodi/internal/domain"
	"github.com/arnarg/bodi/internal/module"
	"github.com/arnarg/bodi/internal/store"
)

type sent struct {
	conv   string
	person int64
	text   string
}

type harness struct {
	m      *Module
	now    time.Time
	sent   []sent
	fail   error // returned by notify when set
	person domain.Person
	env    agent.Env
}

func newHarness(t *testing.T) *harness {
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
	if err := st.SeedHousehold(ctx, config.Household{Members: []config.Member{{Name: "Arnar", Role: "adult", ChatID: "u-arnar"}, {Name: "Ally", Role: "adult", ChatID: "u-ally"}}}); err != nil {
		t.Fatal(err)
	}
	h := &harness{now: at("2026-12-06 14:03")}
	deps := module.Deps{DB: db, Store: st, Location: vienna, Log: slog.New(slog.DiscardHandler), Notify: func(_ context.Context, conv string, pid int64, text string) error {
		if h.fail != nil {
			return h.fail
		}
		h.sent = append(h.sent, sent{conv, pid, text})
		return nil
	}}
	mod, err := New(ctx, deps, nil)
	if err != nil {
		t.Fatal(err)
	}
	h.m = mod.(*Module)
	h.m.now = func() time.Time { return h.now }
	st.SetClock(func() time.Time { return h.now })
	h.person, _, _ = st.PersonByName(ctx, "Arnar")
	h.env = agent.Env{Profile: "assistant", Conversation: chat.DirectConversation("u-arnar"), Person: h.person, Now: h.now, Location: vienna}
	return h
}

func (h *harness) call(t *testing.T, tool string, args string) (string, error) {
	t.Helper()
	for _, tl := range h.m.Tools() {
		if tl.Name == "reminders."+tool {
			return tl.Run(context.Background(), h.env, json.RawMessage(args))
		}
	}
	t.Fatalf("no tool %s", tool)
	return "", nil
}

func (h *harness) must(t *testing.T, tool string, args string) string {
	t.Helper()
	out, err := h.call(t, tool, args)
	if err != nil {
		t.Fatalf("%s %s: %v", tool, args, err)
	}
	return out
}

// tick advances the clock and dispatches.
func (h *harness) tick(t *testing.T, to string) {
	t.Helper()
	h.now = at(to)
	if err := h.m.Dispatch(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestOneOffFiresOnce(t *testing.T) {
	h := newHarness(t)
	out := h.must(t, "add", `{"text":"call mom","in":"20m"}`)
	if !strings.Contains(out, "Sun 6 Dec 2026 14:23") || !strings.Contains(out, "in 20 minutes") {
		t.Fatalf("add said %q", out)
	}
	h.tick(t, "2026-12-06 14:22")
	if len(h.sent) != 0 {
		t.Fatalf("fired early: %+v", h.sent)
	}
	h.tick(t, "2026-12-06 14:24")
	h.tick(t, "2026-12-06 14:30")
	if len(h.sent) != 1 || h.sent[0].text != "⏰ call mom" || h.sent[0].conv != "direct:u-arnar" || h.sent[0].person != h.person.ID {
		t.Fatalf("sent = %+v", h.sent)
	}
	if out := h.must(t, "list", `{}`); out != "no upcoming reminders" {
		t.Fatalf("list = %s", out)
	}
	// Prompt lists it as recently fired, so "snooze that" has an id.
	p, _ := h.m.Prompt(context.Background(), h.env)
	if !strings.Contains(p, "Recently fired") || !strings.Contains(p, "1: call mom, fired today 14:24") {
		t.Fatalf("prompt:\n%s", p)
	}
}

func TestSnoozeAFiredReminder(t *testing.T) {
	h := newHarness(t)
	h.must(t, "add", `{"text":"stretch","at":"2026-12-06T15:00"}`)
	h.tick(t, "2026-12-06 15:00")
	if _, err := h.call(t, "update", `{"id":1,"text":"stretch more"}`); err == nil {
		t.Fatal("update without a new time of a fired reminder should fail")
	}
	out := h.must(t, "update", `{"id":1,"in":"10m"}`)
	if !strings.Contains(out, "15:10") {
		t.Fatalf("update said %q", out)
	}
	h.tick(t, "2026-12-06 15:10")
	if len(h.sent) != 2 {
		t.Fatalf("sent = %+v", h.sent)
	}
}

func TestRepeatingMovesOnAndCatchesUpOnce(t *testing.T) {
	h := newHarness(t)
	out := h.must(t, "add", `{"text":"take out the trash","at":"2026-12-07T19:00","repeat":{"unit":"week","weekdays":["mon","thu"]}}`)
	if !strings.Contains(out, "every week on Mon, Thu") {
		t.Fatalf("add said %q", out)
	}
	h.tick(t, "2026-12-07 19:00")
	// bodi is down for over a week: one late message, then back on schedule.
	h.tick(t, "2026-12-16 12:00")
	h.tick(t, "2026-12-16 12:01")
	if len(h.sent) != 2 || !strings.Contains(h.sent[1].text, "late: this was due Thu 10 Dec 19:00") {
		t.Fatalf("sent = %+v", h.sent)
	}
	list := h.must(t, "list", `{}`)
	if !strings.Contains(list, "Thu 17 Dec 19:00") {
		t.Fatalf("list = %s", list)
	}
	h.must(t, "cancel", `{"id":1}`)
	h.tick(t, "2026-12-17 19:00")
	if len(h.sent) != 2 {
		t.Fatalf("fired after cancel: %+v", h.sent)
	}
}

func TestRepeatStart(t *testing.T) {
	h := newHarness(t) // Sunday 6 Dec, 14:03
	// Weekdays from a Sunday: starts Monday.
	out := h.must(t, "add", `{"text":"standup","at":"2026-12-06T18:00","repeat":{"unit":"week","weekdays":["mon","tue","wed","thu","fri"]}}`)
	if !strings.Contains(out, "Mon 7 Dec 2026 18:00") {
		t.Fatalf("add said %q", out)
	}
	// "Every day at 07:30" given as today 07:30, already past: tomorrow.
	out = h.must(t, "add", `{"text":"vitamins","at":"2026-12-06T07:30","repeat":{"unit":"day"}}`)
	if !strings.Contains(out, "Mon 7 Dec 2026 07:30") {
		t.Fatalf("add said %q", out)
	}
	// A one-off in the past is still refused.
	if _, err := h.call(t, "add", `{"text":"x","at":"2026-12-06T07:30"}`); err == nil || !strings.Contains(err.Error(), "in the past") {
		t.Fatalf("err = %v", err)
	}
}

func TestValidation(t *testing.T) {
	h := newHarness(t)
	for _, args := range []string{
		`{"text":"x"}`,                                   // no time
		`{"text":"x","at":"2026-12-06T09:00"}`,           // past
		`{"text":"x","at":"2026-12-07"}`,                 // no time of day
		`{"text":"x","at":"2026-12-07T09:00","in":"5m"}`, // both
		`{"text":"","in":"5m"}`,
		`{"text":"x","in":"6000d"}`,
		`{"text":"x","in":"5m","repeat":{"unit":"minute"}}`, // too often
		`{"text":"x","in":"5m","person":"Ally"}`,            // no such argument
	} {
		if _, err := h.call(t, "add", args); err == nil {
			t.Errorf("add %s: no error", args)
		}
	}
	h.env.Person = domain.Person{}
	if _, err := h.call(t, "add", `{"text":"x","in":"5m"}`); err == nil {
		t.Error("a stranger could set a reminder")
	}
}

func TestRemindersArePersonScoped(t *testing.T) {
	h := newHarness(t)
	h.must(t, "add", `{"text":"secret","in":"1h"}`)
	ally, _, _ := h.m.st.PersonByName(context.Background(), "Ally")
	h.env.Person = ally
	if _, err := h.call(t, "cancel", `{"id":1}`); err == nil {
		t.Fatal("Ally cancelled Arnar's reminder")
	}
	if _, err := h.call(t, "update", `{"id":1,"in":"5m"}`); err == nil {
		t.Fatal("Ally moved Arnar's reminder")
	}
	if out := h.must(t, "list", `{}`); out != "no upcoming reminders" {
		t.Fatalf("Ally sees %s", out)
	}
}

func TestGroupReminderNamesThePerson(t *testing.T) {
	h := newHarness(t)
	h.env.Conversation = chat.GroupConversation("g1")
	h.must(t, "add", `{"text":"buy milk","in":"5m"}`)
	h.tick(t, "2026-12-06 14:09")
	if len(h.sent) != 1 || h.sent[0].text != "⏰ Arnar: buy milk" || h.sent[0].conv != "group:g1" {
		t.Fatalf("sent = %+v", h.sent)
	}
}

func TestDeliveryFailures(t *testing.T) {
	h := newHarness(t)
	h.must(t, "add", `{"text":"a","in":"5m"}`)
	h.must(t, "add", `{"text":"b","in":"5m"}`)
	// Transport trouble: kept and retried.
	h.fail = errors.New("signal-cli is down")
	h.now = at("2026-12-06 14:09")
	if err := h.m.Dispatch(context.Background()); err == nil {
		t.Fatal("dispatch hid the error")
	}
	h.fail = nil
	h.tick(t, "2026-12-06 14:10")
	if len(h.sent) != 2 {
		t.Fatalf("not retried: %+v", h.sent)
	}
	// Not allowed (profile no longer uses reminders): given up at once.
	h.must(t, "add", `{"text":"c","in":"5m"}`)
	h.fail = fmt.Errorf("nope: %w", module.ErrNotAllowed)
	h.tick(t, "2026-12-06 14:16")
	h.fail = nil
	h.tick(t, "2026-12-06 14:17")
	if len(h.sent) != 2 {
		t.Fatalf("failed reminder was retried: %+v", h.sent)
	}
	if _, err := h.call(t, "update", `{"id":3,"in":"5m"}`); err == nil {
		t.Fatal("a failed reminder could be updated")
	}
}
