package reminders

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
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
	text   string // the plain text (core sends it when phrasing isn't possible)
	notice int64
	n      module.Notice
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
	deps := module.Deps{DB: db, Store: st, Location: vienna, Log: slog.New(slog.DiscardHandler), Notify: func(_ context.Context, conv string, pid int64, n module.Notice) (module.Sent, error) {
		if h.fail != nil {
			return module.Sent{}, h.fail
		}
		id := int64(len(h.sent) + 100)
		h.sent = append(h.sent, sent{conv, pid, n.Text, id, n})
		return module.Sent{NoticeID: id}, nil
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

// react reacts to the i-th sent message as the harness's person.
func (h *harness) react(t *testing.T, i int, emoji string, removed bool) {
	t.Helper()
	if err := h.m.OnReaction(context.Background(), module.Reaction{NoticeID: h.sent[i].notice, Person: h.env.Person, Emoji: emoji, Removed: removed}); err != nil {
		t.Fatal(err)
	}
}

// read delivers a read receipt for the i-th sent message.
func (h *harness) read(t *testing.T, i int) {
	t.Helper()
	if err := h.m.OnRead(context.Background(), module.Read{NoticeID: h.sent[i].notice, Person: h.env.Person, At: h.now}); err != nil {
		t.Fatal(err)
	}
}

// texts lists what was sent from message i on.
func (h *harness) texts(from int) []string {
	var out []string
	for _, s := range h.sent[from:] {
		out = append(out, s.text)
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

// hint ends the first message of a reminder with follow-ups.
const hint = "\n(👍 when it's done, 😴 to snooze it for an hour)"

func TestFollowUpOnce(t *testing.T) {
	h := newHarness(t)
	out := h.must(t, "add", `{"text":"stretch","at":"2026-12-06T15:00","follow_up":true}`)
	if !strings.Contains(out, "follow-up on") {
		t.Fatalf("add said %q", out)
	}
	h.tick(t, "2026-12-06 15:00")
	h.tick(t, "2026-12-06 15:59")
	h.tick(t, "2026-12-06 16:00")
	h.tick(t, "2026-12-06 18:00")
	want := []string{"⏰ stretch" + hint, "⏰ Still to do: stretch"} // the hint only comes once
	if got := h.texts(0); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("sent %q", got)
	}
	// Plain reminders have no hint and no follow-up.
	h.must(t, "add", `{"text":"plain","in":"5m"}`)
	h.tick(t, "2026-12-06 18:05")
	h.tick(t, "2026-12-06 20:00")
	if got := h.texts(2); len(got) != 1 || got[0] != "⏰ plain" {
		t.Fatalf("sent %q", got)
	}
}

func TestThumbsUpStopsTheFollowUpAndTakingItBackRestoresIt(t *testing.T) {
	h := newHarness(t)
	h.must(t, "add", `{"text":"pills","at":"2026-12-06T15:00","follow_up":true}`)
	h.tick(t, "2026-12-06 15:00")
	h.react(t, 0, "👍🏽", false)
	h.tick(t, "2026-12-06 16:00")
	if len(h.sent) != 1 {
		t.Fatalf("followed up after 👍: %q", h.texts(0))
	}
	p, _ := h.m.Prompt(context.Background(), h.env)
	if !strings.Contains(p, "1: pills, fired today 15:00 (done)") {
		t.Fatalf("prompt:\n%s", p)
	}
	h.react(t, 0, "👍🏽", true)
	h.tick(t, "2026-12-06 16:01")
	if got := h.texts(1); len(got) != 1 || !strings.HasPrefix(got[0], "⏰ Still to do: pills") {
		t.Fatalf("sent %q", got)
	}
}

func TestThumbsDownDismisses(t *testing.T) {
	h := newHarness(t)
	h.must(t, "add", `{"text":"pills","at":"2026-12-06T15:00","follow_up":true}`)
	h.tick(t, "2026-12-06 15:00")
	h.react(t, 0, "👎", false)
	h.react(t, 0, "🎉", false) // not an action
	h.tick(t, "2026-12-06 17:00")
	if len(h.sent) != 1 {
		t.Fatalf("sent %q", h.texts(0))
	}
}

func TestSnoozeReactionKeepsTheSchedule(t *testing.T) {
	h := newHarness(t)
	h.must(t, "add", `{"text":"vitamins","at":"2026-12-07T09:00","repeat":{"unit":"day"},"follow_up":true}`)
	h.tick(t, "2026-12-07 09:00")
	h.now = at("2026-12-07 09:05")
	h.react(t, 0, "😴", false)
	if got := h.texts(1); len(got) != 1 || got[0] != "💤 Snoozed until today 10:05" {
		t.Fatalf("sent %q", got)
	}
	if list := h.must(t, "list", `{}`); !strings.Contains(list, `"next": "Tue 8 Dec 09:00`) || !strings.Contains(list, `"next": "today 10:05`) || !strings.Contains(list, `"snoozed": true`) {
		t.Fatalf("list = %s", list)
	}
	h.tick(t, "2026-12-07 10:00") // the follow-up was replaced by the snooze
	h.tick(t, "2026-12-07 10:05")
	if got := h.texts(2); len(got) != 1 || got[0] != "⏰ vitamins" {
		t.Fatalf("sent %q", got)
	}
	// 👍 on the snoozed message counts for the firing: no follow-up at 11:05.
	h.react(t, 2, "✅", false)
	h.tick(t, "2026-12-07 12:00")
	h.tick(t, "2026-12-08 09:00")
	if got := h.texts(3); len(got) != 1 || got[0] != "⏰ vitamins"+hint {
		t.Fatalf("sent %q", got)
	}
}

func TestSnoozeToolByText(t *testing.T) {
	h := newHarness(t)
	h.must(t, "add", `{"text":"standup","at":"2026-12-07T09:00","repeat":{"unit":"week","weekdays":["mon","tue","wed","thu","fri"]}}`)
	if _, err := h.call(t, "snooze", `{"id":1,"in":"15m"}`); err == nil || !strings.Contains(err.Error(), "hasn't fired") {
		t.Fatalf("snoozed before firing: %v", err)
	}
	h.tick(t, "2026-12-07 09:00")
	out := h.must(t, "snooze", `{"id":1,"in":"15m"}`)
	if !strings.Contains(out, "Mon 7 Dec 2026 09:15") {
		t.Fatalf("snooze said %q", out)
	}
	p, _ := h.m.Prompt(context.Background(), h.env)
	if !strings.Contains(p, "1: standup, fired today 09:00 (snoozed until today 09:15)") || !strings.Contains(p, "Tue 8 Dec 09:00") {
		t.Fatalf("prompt:\n%s", p)
	}
	h.tick(t, "2026-12-07 09:15")
	h.tick(t, "2026-12-08 09:00")
	if got := h.texts(0); len(got) != 3 || got[1] != "⏰ standup" {
		t.Fatalf("sent %q", got)
	}
	// Default length, and cancelling drops a pending snooze.
	out = h.must(t, "snooze", `{"id":1}`)
	if !strings.Contains(out, "Tue 8 Dec 2026 10:00") {
		t.Fatalf("snooze said %q", out)
	}
	h.must(t, "cancel", `{"id":1}`)
	h.tick(t, "2026-12-08 10:00")
	if len(h.sent) != 3 {
		t.Fatalf("snooze survived cancel: %q", h.texts(0))
	}
}

func TestFollowUpTurnedOnAfterFiring(t *testing.T) {
	h := newHarness(t)
	h.must(t, "add", `{"text":"water plants","at":"2026-12-07T18:00","repeat":{"unit":"week"}}`)
	h.tick(t, "2026-12-07 18:00")
	h.now = at("2026-12-07 18:10")
	// "Please make sure I finish this one in the future."
	out := h.must(t, "update", `{"id":1,"follow_up":true}`)
	if !strings.Contains(out, "follow-up on") || !strings.Contains(out, "followed up today 19:10") {
		t.Fatalf("update said %q", out)
	}
	h.tick(t, "2026-12-07 19:10")
	h.tick(t, "2026-12-14 18:00")
	want := []string{"⏰ water plants", "⏰ Still to do: water plants", "⏰ water plants" + hint}
	if got := h.texts(0); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("sent %q", got)
	}
	// "Done" in text, then turning it off again.
	out = h.must(t, "done", `{"id":1}`)
	if !strings.Contains(out, "follow-up won't be sent") {
		t.Fatalf("done said %q", out)
	}
	h.tick(t, "2026-12-14 19:00")
	if out := h.must(t, "update", `{"id":1,"follow_up":false}`); !strings.Contains(out, "follow-up off") {
		t.Fatalf("update said %q", out)
	}
	h.tick(t, "2026-12-21 18:00")
	h.tick(t, "2026-12-21 19:00")
	if got := h.texts(3); len(got) != 1 || got[0] != "⏰ water plants" {
		t.Fatalf("sent %q", got)
	}
	// A one-off that already fired can get a follow-up too.
	h.must(t, "add", `{"text":"call back","in":"5m"}`)
	h.tick(t, "2026-12-21 19:05")
	h.must(t, "update", `{"id":2,"follow_up":true}`)
	h.tick(t, "2026-12-21 20:05")
	if got := h.texts(5); len(got) != 1 || !strings.HasPrefix(got[0], "⏰ Still to do: call back") {
		t.Fatalf("sent %q", got)
	}
}

func TestFollowUpTiming(t *testing.T) {
	h := newHarness(t)
	// Would land in quiet hours (22:00-08:00): waits for the morning.
	h.must(t, "add", `{"text":"lock the door","at":"2026-12-06T21:30","follow_up":true}`)
	// Would come after the next occurrence: skipped.
	h.must(t, "add", `{"text":"drink water","at":"2026-12-06T15:00","repeat":{"unit":"minute","interval":30},"follow_up":true}`)
	h.must(t, "cancel", `{"id":2}`)
	h.must(t, "add", `{"text":"drink water","at":"2026-12-06T15:00","repeat":{"unit":"minute","interval":30},"follow_up":true}`)
	h.tick(t, "2026-12-06 15:00")
	h.tick(t, "2026-12-06 15:30")
	h.tick(t, "2026-12-06 21:30")
	h.tick(t, "2026-12-06 22:30")
	for _, s := range h.texts(0) {
		if strings.Contains(s, "Still to do") {
			t.Fatalf("followed up too early: %q", h.texts(0))
		}
	}
	h.must(t, "cancel", `{"id":3}`)
	h.tick(t, "2026-12-07 08:00")
	if got := h.texts(0); !strings.HasPrefix(got[len(got)-1], "⏰ Still to do: lock the door") {
		t.Fatalf("sent %q", got)
	}
}

func TestReactionsAreTheOwners(t *testing.T) {
	h := newHarness(t)
	h.env.Conversation = chat.GroupConversation("g1")
	h.must(t, "add", `{"text":"bins","at":"2026-12-06T15:00","follow_up":true}`)
	h.tick(t, "2026-12-06 15:00")
	ally, _, _ := h.m.st.PersonByName(context.Background(), "Ally")
	h.env.Person = ally
	h.react(t, 0, "👍", false) // core never passes this on; the module ignores it too
	h.tick(t, "2026-12-06 16:00")
	if got := h.texts(0); len(got) != 2 || !strings.HasPrefix(got[1], "⏰ Arnar, still to do: bins") {
		t.Fatalf("sent %q", got)
	}
}

func TestQuietHours(t *testing.T) {
	q, err := parseQuietHours("22:00-08:00")
	if err != nil {
		t.Fatal(err)
	}
	for in, want := range map[string]string{
		"2026-12-06 21:59": "2026-12-06 21:59",
		"2026-12-06 22:00": "2026-12-07 08:00",
		"2026-12-07 03:00": "2026-12-07 08:00",
		"2026-12-07 08:00": "2026-12-07 08:00",
	} {
		if got := q.after(at(in), vienna); !got.Equal(at(want)) {
			t.Errorf("%s → %s, want %s", in, got.In(vienna).Format("2006-01-02 15:04"), want)
		}
	}
	day, _ := parseQuietHours("13:00-14:00")
	if got := day.after(at("2026-12-06 13:30"), vienna); !got.Equal(at("2026-12-06 14:00")) {
		t.Errorf("13:30 → %s", got)
	}
	for _, bad := range []string{"22-08", "22:00", "08:00-08:00"} {
		if _, err := parseQuietHours(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestReactionActions(t *testing.T) {
	for emoji, want := range map[string]string{
		"👍": "done", "👍🏻": "done", "❤️": "done", "❤": "done", "✅": "done",
		"😴": "snooze", "💤": "snooze",
		"👎": "dismissed", "👎🏿": "dismissed",
		"😂": "", "🎉": "",
	} {
		if got := reactionAction(emoji); got != want {
			t.Errorf("%s → %q, want %q", emoji, got, want)
		}
	}
}

func TestRepeatedFollowUps(t *testing.T) {
	h := newHarness(t)
	out := h.must(t, "add", `{"text":"take out the trash","at":"2026-12-06T15:00","follow_up_after":"15m","follow_up_times":3}`)
	if !strings.Contains(out, "up to 3 more messages, one every 15m") || !strings.Contains(out, "for up to 45m") || !strings.Contains(out, "quiet hours, 22:00-08:00") {
		t.Fatalf("add said %q", out)
	}
	if list := h.must(t, "list", `{}`); !strings.Contains(list, `"follow_up": "up to 3 times, every 15m"`) {
		t.Fatalf("list = %s", list)
	}
	for _, tm := range []string{"15:00", "15:14", "15:15", "15:30", "15:45", "16:00", "17:00"} {
		h.tick(t, "2026-12-06 "+tm)
	}
	want := []string{
		"⏰ take out the trash" + hint,
		"⏰ Still to do: take out the trash",
		"⏰ Still to do: take out the trash",
		"⏰ Still to do (last nudge): take out the trash",
	}
	if got := h.texts(0); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("sent %q", got)
	}

	// 👍 on any of them ends the sequence.
	h.must(t, "add", `{"text":"dishes","at":"2026-12-06T18:00","follow_up_after":"15m","follow_up_times":5}`)
	h.tick(t, "2026-12-06 18:00")
	h.tick(t, "2026-12-06 18:15")
	h.react(t, 5, "👍", false)
	h.tick(t, "2026-12-06 18:30")
	h.tick(t, "2026-12-06 19:30")
	if got := h.texts(4); len(got) != 2 {
		t.Fatalf("sent %q", got)
	}
}

func TestFollowUpSequenceEndsAtQuietHours(t *testing.T) {
	h := newHarness(t)
	h.must(t, "add", `{"text":"lock the door","at":"2026-12-06T21:30","follow_up_after":"15m","follow_up_times":5}`)
	for _, tm := range []string{"2026-12-06 21:30", "2026-12-06 21:45", "2026-12-06 22:00", "2026-12-07 08:00", "2026-12-07 09:00"} {
		h.tick(t, tm)
	}
	if got := h.texts(0); len(got) != 2 || !strings.HasPrefix(got[1], "⏰ Still to do (last nudge): lock the door") {
		t.Fatalf("sent %q", got)
	}
}

func TestSnoozeKeepsTheFollowUpCount(t *testing.T) {
	h := newHarness(t)
	h.must(t, "add", `{"text":"call the bank","at":"2026-12-06T15:00","follow_up_after":"15m","follow_up_times":2}`)
	h.tick(t, "2026-12-06 15:00")
	h.tick(t, "2026-12-06 15:15")
	h.now = at("2026-12-06 15:20")
	h.react(t, 1, "😴", false) // until 16:20
	for _, tm := range []string{"15:30", "16:20", "16:35", "16:50", "18:00"} {
		h.tick(t, "2026-12-06 "+tm)
	}
	got := h.texts(0)
	if len(got) != 5 || !strings.HasPrefix(got[3], "⏰ call the bank") || !strings.HasPrefix(got[4], "⏰ Still to do (last nudge): call the bank") {
		t.Fatalf("sent %q", got)
	}
}

func TestFollowUpValidation(t *testing.T) {
	h := newHarness(t)
	for _, args := range []string{
		`{"text":"x","in":"5m","follow_up_times":13}`,
		`{"text":"x","in":"5m","follow_up_times":0}`,
		`{"text":"x","in":"5m","follow_up_after":"1m"}`,
		`{"text":"x","in":"5m","follow_up_after":"2d"}`,
		`{"text":"x","in":"5m","follow_up":false,"follow_up_times":3}`,
	} {
		if _, err := h.call(t, "add", args); err == nil {
			t.Errorf("add %s: no error", args)
		}
	}
	// A group gets one follow-up at most.
	h.env.Conversation = chat.GroupConversation("g1")
	if _, err := h.call(t, "add", `{"text":"x","in":"5m","follow_up_times":3}`); err == nil || !strings.Contains(err.Error(), "group") {
		t.Fatalf("err = %v", err)
	}
	h.must(t, "add", `{"text":"x","in":"5m","follow_up_after":"30m"}`)
	if _, err := h.call(t, "update", `{"id":1,"follow_up_times":2}`); err == nil {
		t.Fatal("a group reminder got two follow-ups")
	}
	if list := h.must(t, "list", `{}`); !strings.Contains(list, `"follow_up": "once, after 30m"`) {
		t.Fatalf("list = %s", list)
	}
}

func TestUpdateToRepeatedFollowUps(t *testing.T) {
	h := newHarness(t)
	h.must(t, "add", `{"text":"stretch","at":"2026-12-06T15:00","follow_up":true}`)
	h.tick(t, "2026-12-06 15:00")
	h.now = at("2026-12-06 15:05")
	// "Keep at me every 20 minutes", said after it fired: covers this one.
	out := h.must(t, "update", `{"id":1,"follow_up_after":"20m","follow_up_times":2}`)
	if !strings.Contains(out, "up to 2 more messages") || !strings.Contains(out, "followed up today 15:25") {
		t.Fatalf("update said %q", out)
	}
	for _, tm := range []string{"15:25", "15:45", "16:05"} {
		h.tick(t, "2026-12-06 "+tm)
	}
	if got := h.texts(1); len(got) != 2 || !strings.HasPrefix(got[1], "⏰ Still to do (last nudge)") {
		t.Fatalf("sent %q", got)
	}
}

func TestFollowUpWaitsForAnUnreadMessage(t *testing.T) {
	h := newHarness(t)
	h.must(t, "add", `{"text":"pills","at":"2026-12-06T15:00","follow_up_after":"15m","follow_up_times":3}`)
	h.tick(t, "2026-12-06 15:00")
	h.now = at("2026-12-06 15:05")
	h.read(t, 0) // read receipts are on
	h.tick(t, "2026-12-06 15:15")
	if len(h.sent) != 2 {
		t.Fatalf("sent %q", h.texts(0))
	}
	// The first follow-up is unread: the next one waits.
	h.tick(t, "2026-12-06 15:30")
	h.tick(t, "2026-12-06 15:45")
	if len(h.sent) != 2 {
		t.Fatalf("stacked on an unread message: %q", h.texts(0))
	}
	p, _ := h.m.Prompt(context.Background(), h.env)
	if !strings.Contains(p, "follow-up once they've read the last message") {
		t.Fatalf("prompt:\n%s", p)
	}
	// Read at 15:50: the next follow-up comes 15 minutes later.
	h.now = at("2026-12-06 15:50")
	h.read(t, 0) // an older one again: changes nothing
	h.read(t, 1)
	h.tick(t, "2026-12-06 16:04")
	if len(h.sent) != 2 {
		t.Fatalf("sent %q", h.texts(0))
	}
	h.tick(t, "2026-12-06 16:05")
	if got := h.texts(2); len(got) != 1 || !strings.HasPrefix(got[0], "⏰ Still to do: pills") {
		t.Fatalf("sent %q", got)
	}
	// 👍 while one is held: nothing more, even after the read.
	h.tick(t, "2026-12-06 16:20")
	h.react(t, 2, "👍", false)
	h.read(t, 2)
	h.tick(t, "2026-12-06 17:00")
	if len(h.sent) != 3 {
		t.Fatalf("sent %q", h.texts(0))
	}
}

func TestFollowUpsAreNotHeldWithoutReadReceipts(t *testing.T) {
	h := newHarness(t)
	h.must(t, "add", `{"text":"pills","at":"2026-12-06T15:00","follow_up":true}`)
	h.tick(t, "2026-12-06 15:00")
	h.tick(t, "2026-12-06 16:00")
	if len(h.sent) != 2 {
		t.Fatalf("sent %q", h.texts(0))
	}
	// Receipts seen, but over 30 days ago: taken as turned off.
	h.read(t, 1)
	h.must(t, "add", `{"text":"bills","at":"2027-01-10T15:00","follow_up":true}`)
	h.tick(t, "2027-01-10 15:00")
	h.tick(t, "2027-01-10 16:00")
	if got := h.texts(2); len(got) != 2 {
		t.Fatalf("sent %q", got)
	}
}

func TestToolSchemasAreJSON(t *testing.T) {
	h := newHarness(t)
	for _, tl := range h.m.Tools() {
		if tl.Parameters == nil {
			continue // takes no arguments
		}
		var v struct {
			Properties map[string]json.RawMessage `json:"properties"`
		}
		if err := json.Unmarshal(tl.Parameters, &v); err != nil || len(v.Properties) == 0 {
			t.Errorf("%s: %v\n%s", tl.Name, err, tl.Parameters)
		}
	}
}

func TestNoticesAskToBePhrased(t *testing.T) {
	h := newHarness(t)
	h.must(t, "add", `{"text":"bake bread","at":"2026-12-07T09:00","follow_up_after":"30m","follow_up_times":2}`)
	h.tick(t, "2026-12-07 09:00")
	h.react(t, 0, "😴", false)
	h.tick(t, "2026-12-07 10:00")
	h.tick(t, "2026-12-07 10:30")
	h.tick(t, "2026-12-07 11:00")
	if len(h.sent) != 5 {
		t.Fatalf("sent %q", h.texts(0))
	}
	want := []struct {
		phrase, prefix, suffix string
		earlier                []int64 // the firing's messages so far
	}{
		{`Remind Arnar of what they asked you to remind them of, in their words: "bake bread".`, "⏰ ", hint, nil},
		{`Arnar reacted to snooze their reminder "bake bread". Confirm briefly that you'll remind them again in 1 hour (today 10:00).`, "", "", []int64{100}},
		{`Arnar snoozed their reminder "bake bread" and it's time now: remind them again.`, "⏰ ", "", []int64{100, 101}},
		{`Nudge Arnar again about their reminder "bake bread": it went off today 09:00 and they haven't said it's done. This is nudge 1 of at most 2.`, "⏰ ", "", []int64{100, 101, 102}},
		{`Nudge Arnar again about their reminder "bake bread": it went off today 09:00 and they haven't said it's done. This is your last nudge about it (2 of 2); say so.`, "⏰ ", "", []int64{100, 101, 102, 103}},
	}
	for i, w := range want {
		n := h.sent[i].n
		if n.Phrase != w.phrase || n.Prefix != w.prefix || n.Suffix != w.suffix || !slices.Equal(n.Earlier, w.earlier) {
			t.Errorf("notice %d = %+v", i, n)
		}
	}
	// A late reminder says so.
	h.must(t, "add", `{"text":"water","at":"2026-12-07T12:00"}`)
	h.tick(t, "2026-12-07 12:30")
	if n := h.sent[5].n; !strings.HasSuffix(n.Phrase, "It was due today 12:00; it's late because you were offline, so say it's late.") ||
		!strings.Contains(n.Text, "(late: this was due today 12:00)") {
		t.Fatalf("late notice = %+v", n)
	}
}
