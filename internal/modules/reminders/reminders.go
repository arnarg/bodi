// Package reminders lets a household member ask the bot to remind them of
// something at a time, once or repeating. A reminder belongs to the person
// who set it and fires as a message in the conversation it was set from
// (docs/modules/reminders.md).
package reminders

import (
	"context"
	"database/sql"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/arnarg/bodi/internal/agent"
	"github.com/arnarg/bodi/internal/database"
	"github.com/arnarg/bodi/internal/module"
	"github.com/arnarg/bodi/internal/modules/reminders/remindersdb"
	"github.com/arnarg/bodi/internal/sched"
	"github.com/arnarg/bodi/internal/store"
)

//go:embed migrations/*.sql
var migrations embed.FS

// Config is the `modules.reminders` section.
type Config struct {
	// MaxPerPerson caps pending reminders per person.
	MaxPerPerson int `yaml:"max_per_person"`
	// FollowUpAfter is how long after a reminder with follow_up fires
	// the follow-up is sent, unless it was acknowledged; the default gap
	// between follow-ups when a reminder doesn't set its own.
	FollowUpAfter string `yaml:"follow_up_after"`
	// MaxFollowUps caps how many follow-ups one firing can get.
	MaxFollowUps int `yaml:"max_follow_ups"`
	// Snooze is how long a 😴 reaction snoozes for.
	Snooze string `yaml:"snooze"`
	// QuietHours ("22:00-08:00"): a first follow-up waits until it ends, a
	// later one ends the sequence. Reminders and snoozes still fire at the
	// time asked for. "" turns it off.
	QuietHours string `yaml:"quiet_hours"`
}

const (
	// checkEvery is how often due reminders are looked for, so a reminder
	// fires at most this late while bodi is running.
	checkEvery = 20 * time.Second
	// lateAfter is when a fired reminder says it's late (bodi was down).
	lateAfter = 5 * time.Minute
	// giveUpAfter is how long a reminder that can't be sent is retried.
	giveUpAfter = 24 * time.Hour
	// maxAhead is the furthest ahead a reminder can be set.
	maxAhead = 5 * 366 * 24 * time.Hour
	// firedWindow is how far back the prompt lists fired reminders, so
	// "snooze that" can find the id.
	firedWindow = 24 * time.Hour
	// minFollowUpGap is the shortest gap between follow-ups.
	minFollowUpGap = 5 * time.Minute
	// receiptsWindow: someone who sent a read receipt for a reminder
	// message this recently is taken to have read receipts on, so their
	// follow-ups wait while the last message is unread.
	receiptsWindow = 30 * 24 * time.Hour
)

const tsLayout = "2006-01-02T15:04:05Z" // UTC, sorts as text

// Module is the reminders module.
type Module struct {
	cfg           Config
	db            *sql.DB
	q             *remindersdb.Queries
	st            *store.Store
	loc           *time.Location
	notify        module.Notifier
	log           *slog.Logger
	now           func() time.Time
	followUpAfter time.Duration
	snooze        time.Duration
	quiet         quietHours
}

// New is the module.Factory.
func New(ctx context.Context, deps module.Deps, node *yaml.Node) (module.Module, error) {
	cfg := Config{MaxPerPerson: 100, FollowUpAfter: "1h", MaxFollowUps: 12, Snooze: "1h", QuietHours: "22:00-08:00"}
	if err := module.Decode(node, &cfg); err != nil {
		return nil, fmt.Errorf("modules.reminders: %w", err)
	}
	if cfg.MaxPerPerson < 1 {
		return nil, errors.New("modules.reminders: max_per_person must be at least 1")
	}
	if cfg.MaxFollowUps < 1 {
		return nil, errors.New("modules.reminders: max_follow_ups must be at least 1")
	}
	followUpAfter, err := parseDuration(cfg.FollowUpAfter)
	if err != nil || followUpAfter < minFollowUpGap {
		return nil, fmt.Errorf("modules.reminders: follow_up_after %q: want a duration of at least 5m", cfg.FollowUpAfter)
	}
	snooze, err := parseDuration(cfg.Snooze)
	if err != nil || snooze < time.Minute {
		return nil, fmt.Errorf("modules.reminders: snooze %q: want a duration of at least 1m", cfg.Snooze)
	}
	quiet, err := parseQuietHours(cfg.QuietHours)
	if err != nil {
		return nil, fmt.Errorf("modules.reminders: %w", err)
	}
	mig, err := fs.Sub(migrations, "migrations")
	if err != nil {
		return nil, err
	}
	if err := database.MigrateFS(ctx, deps.DB, mig, "goose_reminders"); err != nil {
		return nil, err
	}
	loc := deps.Location
	if loc == nil {
		loc = time.Local
	}
	log := deps.Log
	if log == nil {
		log = slog.Default()
	}
	return &Module{cfg: cfg, db: deps.DB, q: remindersdb.New(deps.DB), st: deps.Store, loc: loc, notify: deps.Notify, log: log, now: time.Now,
		followUpAfter: followUpAfter, snooze: snooze, quiet: quiet}, nil
}

func (m *Module) Name() string { return "reminders" }

func (m *Module) Jobs() []sched.Job {
	return []sched.Job{{Name: "reminders.dispatch", Every: checkEvery, AtStart: true, Quiet: true, Run: m.Dispatch}}
}

var errNoPerson = errors.New("reminders are only kept for household members")

// Prompt explains how to set reminders and lists the person's upcoming
// and recently fired ones.
func (m *Module) Prompt(ctx context.Context, env agent.Env) (string, error) {
	if env.Person.ID == 0 {
		return "", nil
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, `- When someone asks to be reminded, set it with reminders.add. It fires as a message in this chat.
- Give "at" as a local date and time (YYYY-MM-DDTHH:MM, %s), or "in" as a duration from now ("20m", "2h30m", "3d"). Use "in" for relative requests like "in 20 minutes".
- Vague times: morning 09:00, noon 12:00, afternoon 15:00, evening 18:00, tonight 20:00; a day without a time means 09:00. Say which time you picked.
- Repeating reminders take "repeat", e.g. {"unit":"day"}, {"unit":"week","weekdays":["mon","thu"]}, {"unit":"month"}, {"unit":"week","interval":2}. Weekdays only: {"unit":"week","weekdays":["mon","tue","wed","thu","fri"]}.
- Write the text as the thing to do ("take out the trash"), not "remind me to …".
- Always tell the person the exact time the tool confirms.
- If they want to be held to it ("make sure I…", "nag me", "don't let me forget"), set follow_up: true. Unless they confirm, they then get one more message %s after it fires. They can turn this on or off later, also for one that just fired ("make sure I do this one in the future"): reminders.update with follow_up.
- To keep following up until they confirm ("every 15 minutes until I've done it"), set follow_up_after to the gap ("15m") and follow_up_times to how many follow-ups at most: their limit ("for an hour" every 15m is 4), or %d (the most allowed) if they gave none. Don't use repeat for this: repeat keeps firing whether or not they did it. In a group chat only one follow-up is allowed.
- Follow-ups stop when they confirm, at quiet hours (%s), and at the reminder's next occurrence. A follow-up also waits while they haven't read the previous message.
- To snooze one that fired ("again in 15 minutes", "later", "remind me tomorrow"), use reminders.snooze with its id; it doesn't move a repeating reminder's schedule. To move or change the reminder itself, use reminders.update.
- When they say they did it, use reminders.done so no follow-up comes.
- Reactions to reminder messages are handled automatically (👍 done, 😴 snooze %s, 👎 no follow-up); don't act on them again.
`, m.loc, shortDuration(m.followUpAfter), m.cfg.MaxFollowUps, m.quietDesc(), shortDuration(m.snooze))
	now := m.now()
	pending, err := m.q.PendingForPerson(ctx, env.Person.ID)
	if err != nil {
		return "", err
	}
	if len(pending) == 0 {
		fmt.Fprintf(&sb, "- %s has no upcoming reminders.\n", env.Person.Name)
	} else {
		fmt.Fprintf(&sb, "- Upcoming reminders for %s (id: text, when):\n", env.Person.Name)
		for i, r := range pending {
			if i == 20 {
				fmt.Fprintf(&sb, "  - … and %d more (reminders.list)\n", len(pending)-20)
				break
			}
			fmt.Fprintf(&sb, "  - %d: %s, %s\n", r.ID, r.Body, m.describeWhen(r, now))
		}
	}
	fired, err := m.q.RecentFirings(ctx, remindersdb.RecentFiringsParams{PersonID: env.Person.ID, FiredAt: utc(now.Add(-firedWindow))})
	if err != nil {
		return "", err
	}
	if len(fired) > 0 {
		sb.WriteString("- Recently fired (id: text, when, state):\n")
		for _, f := range fired {
			at, _ := time.Parse(tsLayout, f.FiredAt)
			fmt.Fprintf(&sb, "  - %d: %s, fired %s%s\n", f.ReminderID, f.Body, m.fmtTime(at, now), m.firingState(f.Outcome, f.NextAt, f.NextKind, now))
		}
	}
	return sb.String(), nil
}

// firingState describes what's left of a firing, for the prompt.
func (m *Module) firingState(outcome string, nextAt *string, kind string, now time.Time) string {
	if outcome != outcomeOpen {
		return " (" + outcome + ")"
	}
	if kind == kindAwaitingRead {
		return " (follow-up once they've read the last message, unless they confirm)"
	}
	if nextAt == nil {
		return ""
	}
	next, _ := time.Parse(tsLayout, *nextAt)
	if kind == kindSnooze {
		return " (snoozed until " + m.fmtTime(next, now) + ")"
	}
	return " (follow-up " + m.fmtTime(next, now) + " unless they confirm)"
}

// whenArgs are the time fields shared by add and update.
type whenArgs struct {
	At     string  `json:"at"`
	In     string  `json:"in"`
	Repeat *Repeat `json:"repeat"`
}

const whenSchema = `
	"at":{"type":"string","description":"local date and time, YYYY-MM-DDTHH:MM"},
	"in":{"type":"string","description":"duration from now instead of at, e.g. 20m, 1h30m, 2d, 1w"},
	"repeat":{"type":"object","description":"for repeating reminders; the first one fires at at/in","properties":{
		"unit":{"type":"string","enum":["minute","hour","day","week","month","year"]},
		"interval":{"type":"integer","minimum":1,"description":"every N units, default 1"},
		"weekdays":{"type":"array","items":{"type":"string","enum":["mon","tue","wed","thu","fri","sat","sun"]},"description":"unit week only: which days"}},
		"required":["unit"],"additionalProperties":false}`

// followUpDoc describes follow_up in tool schemas (inside a JSON string).
const followUpDoc = "true to hold them to it: unless they confirm (a thumbs-up reaction, or saying it's done), one more message is sent a while after it fires. For \\\"make sure I…\\\", \\\"nag me\\\"."

// followUpSchema is the follow-up fields of add and update.
func (m *Module) followUpSchema(extra string) string {
	return `
		"follow_up":{"type":"boolean","description":"` + followUpDoc + extra + `"},
		"follow_up_after":{"type":"string","description":"gap before each follow-up, e.g. 15m (default ` + shortDuration(m.followUpAfter) + `); implies follow_up"},
		"follow_up_times":{"type":"integer","minimum":1,"maximum":` + fmt.Sprint(m.cfg.MaxFollowUps) + `,"description":"how many follow-ups at most, for \"every 15 minutes until I've done it\" (default 1; only 1 in a group chat); implies follow_up"}`
}

func (m *Module) Tools() []agent.Tool {
	return []agent.Tool{
		{
			Name:        "reminders.add",
			Description: "Set a reminder for the person you're talking to. It's sent to this chat at the given time. Give exactly one of at and in.",
			Mutates:     true,
			Parameters: json.RawMessage(`{"type":"object","properties":{
				"text":{"type":"string","description":"what to remind them of, e.g. \"take out the trash\""},` + whenSchema + `,` + m.followUpSchema("") + `},
				"required":["text"],"additionalProperties":false}`),
			Run: m.add,
		},
		{
			Name: "reminders.snooze",
			Description: "Send a reminder that already fired again later, e.g. \"remind me again in 15 minutes\". " +
				"A repeating reminder keeps its schedule. Without at or in, it snoozes for " + shortDuration(m.snooze) + ".",
			Mutates: true,
			Parameters: json.RawMessage(`{"type":"object","properties":{
				"id":{"type":"integer"},
				"at":{"type":"string","description":"local date and time, YYYY-MM-DDTHH:MM"},
				"in":{"type":"string","description":"duration from now instead of at, e.g. 15m, 2h"}},
				"required":["id"],"additionalProperties":false}`),
			Run: m.snoozeTool,
		},
		{
			Name:        "reminders.done",
			Description: "Mark the latest firing of a reminder as done, so no follow-up or snooze of it is sent.",
			Mutates:     true,
			Parameters: json.RawMessage(`{"type":"object","properties":{
				"id":{"type":"integer"}},"required":["id"],"additionalProperties":false}`),
			Run: m.done,
		},
		{
			Name:        "reminders.list",
			Description: "The upcoming reminders of the person you're talking to.",
			Run:         m.list,
		},
		{
			Name: "reminders.update",
			Description: "Change or move one of the person's reminders, including one that already fired, or change its follow-ups. " +
				"Give at or in for a new time; omitted fields stay as they are. To send a fired one again later, use reminders.snooze.",
			Mutates: true,
			Parameters: json.RawMessage(`{"type":"object","properties":{
				"id":{"type":"integer"},
				"text":{"type":"string"},` + whenSchema + `,
				"stop_repeating":{"type":"boolean","description":"make a repeating reminder fire only once more"},` +
				m.followUpSchema(" Turning it on also covers the latest firing if it's still open.") + `},
				"required":["id"],"additionalProperties":false}`),
			Run: m.update,
		},
		{
			Name:        "reminders.cancel",
			Description: "Cancel one of the person's upcoming reminders (all future repeats too).",
			Mutates:     true,
			Parameters: json.RawMessage(`{"type":"object","properties":{
				"id":{"type":"integer"}},"required":["id"],"additionalProperties":false}`),
			Run: m.cancel,
		},
	}
}

func (m *Module) add(ctx context.Context, env agent.Env, raw json.RawMessage) (string, error) {
	args, err := agent.Args[struct {
		Text string `json:"text"`
		whenArgs
		followUpArgs
	}](raw)
	if err != nil {
		return "", err
	}
	if env.Person.ID == 0 {
		return "", errNoPerson
	}
	text, err := cleanText(args.Text)
	if err != nil {
		return "", err
	}
	if args.Repeat != nil {
		if err := args.Repeat.normalize(); err != nil {
			return "", err
		}
	}
	now := m.now()
	anchor, due, err := m.start(args.whenArgs, args.Repeat, now)
	if err != nil {
		return "", err
	}
	fu := remindersdb.Reminder{ConversationID: env.Conversation.ID}
	if args.followUpArgs.set() {
		if fu, err = m.followUpPolicy(args.followUpArgs, fu); err != nil {
			return "", err
		}
	}
	if n, err := m.q.CountPending(ctx, env.Person.ID); err != nil {
		return "", err
	} else if n >= int64(m.cfg.MaxPerPerson) {
		return "", fmt.Errorf("%s already has %d upcoming reminders; cancel some first", env.Person.Name, n)
	}
	ts := m.st.TS()
	id, err := m.q.InsertReminder(ctx, remindersdb.InsertReminderParams{
		PersonID: env.Person.ID, ConversationID: env.Conversation.ID, Profile: env.Profile, Body: text,
		DueAt: utc(due), AnchorAt: utc(anchor), RepeatJson: args.Repeat.marshal(),
		FollowUpTimes: fu.FollowUpTimes, FollowUpAfterS: fu.FollowUpAfterS, CreatedAt: ts, UpdatedAt: ts,
	})
	if err != nil {
		return "", err
	}
	out := fmt.Sprintf("reminder %d set: %q %s", id, text, m.describe(due, args.Repeat, now))
	if fu.FollowUpTimes > 0 {
		out += "; " + m.followUpNote(fu)
	}
	return out, nil
}

func (m *Module) list(ctx context.Context, env agent.Env, _ json.RawMessage) (string, error) {
	if env.Person.ID == 0 {
		return "", errNoPerson
	}
	rows, err := m.q.PendingForPerson(ctx, env.Person.ID)
	if err != nil {
		return "", err
	}
	type item struct {
		ID       int64  `json:"id"`
		Text     string `json:"text"`
		Next     string `json:"next"`
		Repeat   string `json:"repeat,omitempty"`
		FollowUp string `json:"follow_up,omitempty"`
		Snoozed  bool   `json:"snoozed,omitempty"`
		Chat     string `json:"chat"`
	}
	now := m.now()
	out := make([]item, 0, len(rows))
	chat := func(conv string) string {
		if conv != env.Conversation.ID {
			return "another chat"
		}
		return "this chat"
	}
	for _, r := range rows {
		due, _ := time.Parse(tsLayout, r.DueAt)
		it := item{ID: r.ID, Text: r.Body, Next: m.fmtTime(due, now) + " (" + relative(due.Sub(now)) + ")", FollowUp: m.followUpSummary(r), Chat: chat(r.ConversationID)}
		if rule, err := parseRepeat(r.RepeatJson); err == nil && rule != nil {
			it.Repeat = rule.String()
		}
		out = append(out, it)
	}
	fired, err := m.q.RecentFirings(ctx, remindersdb.RecentFiringsParams{PersonID: env.Person.ID, FiredAt: utc(now)})
	if err != nil {
		return "", err
	}
	for _, f := range fired {
		if f.Outcome != outcomeOpen || f.NextKind != kindSnooze || f.NextAt == nil {
			continue
		}
		r, err := m.q.GetReminderByID(ctx, f.ReminderID)
		if err != nil {
			return "", err
		}
		next, _ := time.Parse(tsLayout, *f.NextAt)
		out = append(out, item{ID: r.ID, Text: r.Body, Next: m.fmtTime(next, now) + " (" + relative(next.Sub(now)) + ")",
			FollowUp: m.followUpSummary(r), Snoozed: true, Chat: chat(r.ConversationID)})
	}
	if len(out) == 0 {
		return "no upcoming reminders", nil
	}
	return agent.JSON(out)
}

func (m *Module) update(ctx context.Context, env agent.Env, raw json.RawMessage) (string, error) {
	args, err := agent.Args[struct {
		ID            int64  `json:"id"`
		Text          string `json:"text"`
		StopRepeating bool   `json:"stop_repeating"`
		whenArgs
		followUpArgs
	}](raw)
	if err != nil {
		return "", err
	}
	r, err := m.own(ctx, env, args.ID)
	if err != nil {
		return "", err
	}
	if r.Status != "pending" && r.Status != "done" {
		return "", fmt.Errorf("reminder %d is %s; set a new one with reminders.add instead", r.ID, r.Status)
	}
	var fu remindersdb.Reminder
	if args.followUpArgs.set() {
		if fu, err = m.followUpPolicy(args.followUpArgs, r); err != nil {
			return "", err
		}
	}
	changes := args.Text != "" || args.At != "" || args.In != "" || args.Repeat != nil || args.StopRepeating
	if !changes {
		if !args.followUpArgs.set() {
			return "", errors.New("nothing to change")
		}
		note, err := m.setFollowUp(ctx, r, fu)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("reminder %d %q: %s", r.ID, r.Body, note), nil
	}
	text := r.Body
	if args.Text != "" {
		if text, err = cleanText(args.Text); err != nil {
			return "", err
		}
	}
	rule, err := parseRepeat(r.RepeatJson)
	if err != nil {
		return "", fmt.Errorf("reminder %d has a broken repeat rule: %w", r.ID, err)
	}
	if args.Repeat != nil {
		if err := args.Repeat.normalize(); err != nil {
			return "", err
		}
		rule = args.Repeat
	}
	if args.StopRepeating {
		rule = nil
	}
	now := m.now()
	due, _ := time.Parse(tsLayout, r.DueAt)
	anchor, _ := time.Parse(tsLayout, r.AnchorAt)
	switch {
	case args.At != "" || args.In != "":
		if anchor, due, err = m.start(args.whenArgs, rule, now); err != nil {
			return "", err
		}
	case r.Status == "done":
		return "", fmt.Errorf("reminder %d already fired; give a new time with at or in", r.ID)
	case args.Repeat != nil:
		// New rule, same start: the next occurrence from the old anchor.
		due = rule.Next(anchor, now, m.loc)
	}
	n, err := m.q.UpdateReminder(ctx, remindersdb.UpdateReminderParams{
		Body: text, DueAt: utc(due), AnchorAt: utc(anchor), RepeatJson: rule.marshal(), UpdatedAt: m.st.TS(),
		PersonID: env.Person.ID, ID: r.ID,
	})
	if err != nil {
		return "", err
	}
	if n == 0 {
		return "", fmt.Errorf("reminder %d changed meanwhile; try again", r.ID)
	}
	out := fmt.Sprintf("reminder %d updated: %q %s", r.ID, text, m.describe(due, rule, now))
	if args.followUpArgs.set() {
		if r, err = m.own(ctx, env, r.ID); err != nil {
			return "", err
		}
		note, err := m.setFollowUp(ctx, r, fu)
		if err != nil {
			return "", err
		}
		out += "; " + note
	}
	return out, nil
}

// own returns one of the person's reminders.
func (m *Module) own(ctx context.Context, env agent.Env, id int64) (remindersdb.Reminder, error) {
	if env.Person.ID == 0 {
		return remindersdb.Reminder{}, errNoPerson
	}
	r, err := m.q.GetReminder(ctx, remindersdb.GetReminderParams{PersonID: env.Person.ID, ID: id})
	if errors.Is(err, sql.ErrNoRows) {
		return r, fmt.Errorf("%s has no reminder %d", env.Person.Name, id)
	}
	return r, err
}

// latestFiring is the last time one of the person's reminders fired.
func (m *Module) latestFiring(ctx context.Context, r remindersdb.Reminder) (remindersdb.Firing, error) {
	f, err := m.q.LatestFiring(ctx, remindersdb.LatestFiringParams{PersonID: r.PersonID, ReminderID: r.ID})
	if errors.Is(err, sql.ErrNoRows) {
		return f, fmt.Errorf("reminder %d hasn't fired yet; use reminders.update to move it", r.ID)
	}
	return f, err
}

// followUpArgs are the follow-up fields of add and update.
type followUpArgs struct {
	FollowUp *bool  `json:"follow_up"`
	After    string `json:"follow_up_after"`
	Times    *int64 `json:"follow_up_times"`
}

func (a followUpArgs) set() bool { return a.FollowUp != nil || a.After != "" || a.Times != nil }

// followUpPolicy applies a's follow-up fields to cur (the reminder, or a
// new one with only its conversation set) and returns the result in
// FollowUpTimes and FollowUpAfterS. Fields not given keep their value;
// turning follow-ups on without a count means one.
func (m *Module) followUpPolicy(a followUpArgs, cur remindersdb.Reminder) (remindersdb.Reminder, error) {
	if a.FollowUp != nil && !*a.FollowUp {
		if a.After != "" || a.Times != nil {
			return cur, errors.New("follow_up false turns follow-ups off; leave out follow_up_after and follow_up_times")
		}
		cur.FollowUpTimes, cur.FollowUpAfterS = 0, 0
		return cur, nil
	}
	if a.After != "" {
		d, err := parseDuration(a.After)
		if err != nil || d < minFollowUpGap || d > firedWindow {
			return cur, fmt.Errorf("follow_up_after %q: want a duration from 5m to 24h", a.After)
		}
		cur.FollowUpAfterS = int64(d / time.Second)
	}
	switch {
	case a.Times != nil && (*a.Times < 1 || *a.Times > int64(m.cfg.MaxFollowUps)):
		return cur, fmt.Errorf("follow_up_times must be 1 to %d", m.cfg.MaxFollowUps)
	case a.Times != nil:
		cur.FollowUpTimes = *a.Times
	case cur.FollowUpTimes == 0:
		cur.FollowUpTimes = 1
	}
	if cur.FollowUpTimes > 1 && strings.HasPrefix(cur.ConversationID, "group:") {
		return cur, errors.New("in a group chat a reminder gets at most one follow-up; repeated follow-ups work in a direct chat")
	}
	return cur, nil
}

// setFollowUp sets a reminder's follow-ups (fu's FollowUpTimes and
// FollowUpAfterS). Turning them on also follows up its latest firing, if
// that's recent and still open ("make sure I do this one"), and a new gap
// moves a pending follow-up to that gap from now; turning them off drops
// pending follow-ups.
func (m *Module) setFollowUp(ctx context.Context, r remindersdb.Reminder, fu remindersdb.Reminder) (string, error) {
	n, err := m.q.SetFollowUp(ctx, remindersdb.SetFollowUpParams{
		FollowUpTimes: fu.FollowUpTimes, FollowUpAfterS: fu.FollowUpAfterS, UpdatedAt: m.st.TS(), PersonID: r.PersonID, ID: r.ID,
	})
	if err != nil {
		return "", err
	}
	if n == 0 {
		return "", fmt.Errorf("reminder %d changed meanwhile; try again", r.ID)
	}
	if fu.FollowUpTimes == 0 {
		if err := m.q.DropFollowUps(ctx, remindersdb.DropFollowUpsParams{UpdatedAt: m.st.TS(), ReminderID: r.ID}); err != nil {
			return "", err
		}
		return "follow-up off", nil
	}
	oldGap := m.followUpEvery(r)
	r.FollowUpTimes, r.FollowUpAfterS = fu.FollowUpTimes, fu.FollowUpAfterS
	note := m.followUpNote(r)
	now := m.now()
	f, err := m.q.LatestFiring(ctx, remindersdb.LatestFiringParams{PersonID: r.PersonID, ReminderID: r.ID})
	if errors.Is(err, sql.ErrNoRows) {
		return note, nil
	} else if err != nil {
		return "", err
	}
	firedAt, _ := time.Parse(tsLayout, f.FiredAt)
	if f.Outcome != outcomeOpen || now.Sub(firedAt) > firedWindow {
		return note, nil
	}
	switch f.NextKind {
	case "":
	case kindFollowUp:
		if m.followUpEvery(r) == oldGap && f.FollowUpsSent < m.followUpTimes(r) {
			return note, nil // the pending one stays as it is
		}
	default:
		return note, nil // a snooze, or a follow-up waiting for a read
	}
	at := m.nextFollowUp(r, f.FollowUpsSent, now, pendingDue(r))
	if at == nil {
		if f.NextKind == kindFollowUp { // none left under the new count
			return note, m.q.DropFollowUps(ctx, remindersdb.DropFollowUpsParams{UpdatedAt: m.st.TS(), ReminderID: r.ID})
		}
		return note, nil
	}
	next, _ := time.Parse(tsLayout, *at)
	if err := m.schedule(ctx, f.ID, next, kindFollowUp); err != nil {
		return "", err
	}
	return note + "; the one that just fired is followed up " + m.fmtTime(next, now), nil
}

// followUpNote tells the model what follow-ups a reminder now has.
func (m *Module) followUpNote(r remindersdb.Reminder) string {
	every := m.followUpEvery(r)
	if r.FollowUpTimes == 1 {
		return fmt.Sprintf("follow-up on: unless they react 👍 or say it's done, one more message %s after it fires", shortDuration(every))
	}
	s := fmt.Sprintf("follow-ups on: unless they react 👍 or say it's done, up to %d more messages, one every %s after it fires (for up to %s)",
		r.FollowUpTimes, shortDuration(every), shortDuration(every*time.Duration(r.FollowUpTimes)))
	if q := m.quietDesc(); q != "" {
		s += "; they stop at quiet hours, " + q
	}
	return s
}

// followUpSummary is a reminder's follow-ups for reminders.list.
func (m *Module) followUpSummary(r remindersdb.Reminder) string {
	switch r.FollowUpTimes {
	case 0:
		return ""
	case 1:
		return "once, after " + shortDuration(m.followUpEvery(r))
	}
	return fmt.Sprintf("up to %d times, every %s", r.FollowUpTimes, shortDuration(m.followUpEvery(r)))
}

func (m *Module) quietDesc() string {
	if m.quiet.from == m.quiet.to {
		return ""
	}
	return strings.ReplaceAll(strings.TrimSpace(m.cfg.QuietHours), " ", "")
}

func (m *Module) snoozeTool(ctx context.Context, env agent.Env, raw json.RawMessage) (string, error) {
	args, err := agent.Args[struct {
		ID int64  `json:"id"`
		At string `json:"at"`
		In string `json:"in"`
	}](raw)
	if err != nil {
		return "", err
	}
	r, err := m.own(ctx, env, args.ID)
	if err != nil {
		return "", err
	}
	f, err := m.latestFiring(ctx, r)
	if err != nil {
		return "", err
	}
	now := m.now()
	until := now.Add(m.snooze).Truncate(time.Second)
	if args.At != "" || args.In != "" {
		if until, err = m.parseWhen(args.At, args.In, now, false); err != nil {
			return "", err
		}
	}
	if err := m.schedule(ctx, f.ID, until, kindSnooze); err != nil {
		return "", err
	}
	return fmt.Sprintf("reminder %d snoozed: %q is sent again %s", r.ID, r.Body, m.describe(until, nil, now)), nil
}

func (m *Module) done(ctx context.Context, env agent.Env, raw json.RawMessage) (string, error) {
	args, err := agent.Args[struct {
		ID int64 `json:"id"`
	}](raw)
	if err != nil {
		return "", err
	}
	r, err := m.own(ctx, env, args.ID)
	if err != nil {
		return "", err
	}
	f, err := m.latestFiring(ctx, r)
	if err != nil {
		return "", err
	}
	if _, err := m.q.SetOutcome(ctx, remindersdb.SetOutcomeParams{Outcome: outcomeDone, UpdatedAt: m.st.TS(), ID: f.ID}); err != nil {
		return "", err
	}
	out := fmt.Sprintf("reminder %d %q marked done", r.ID, r.Body)
	if f.Outcome == outcomeOpen && f.NextKind == kindSnooze {
		out += "; its snooze won't be sent"
	} else if f.Outcome == outcomeOpen && f.NextKind != "" {
		out += "; its follow-up won't be sent"
	}
	if r.Status == "pending" {
		out += "; " + m.describeWhen(r, m.now()) + " is still on"
	}
	return out, nil
}

func (m *Module) cancel(ctx context.Context, env agent.Env, raw json.RawMessage) (string, error) {
	args, err := agent.Args[struct {
		ID int64 `json:"id"`
	}](raw)
	if err != nil {
		return "", err
	}
	if env.Person.ID == 0 {
		return "", errNoPerson
	}
	n, err := m.q.CancelReminder(ctx, remindersdb.CancelReminderParams{UpdatedAt: m.st.TS(), PersonID: env.Person.ID, ID: args.ID})
	if err != nil {
		return "", err
	}
	cleared, err := m.q.ClearFirings(ctx, remindersdb.ClearFiringsParams{UpdatedAt: m.st.TS(), PersonID: env.Person.ID, ReminderID: args.ID})
	if err != nil {
		return "", err
	}
	if n+cleared == 0 {
		return "", fmt.Errorf("%s has no upcoming reminder %d", env.Person.Name, args.ID)
	}
	return fmt.Sprintf("cancelled reminder %d", args.ID), nil
}

// Dispatch sends every due reminder. Repeating ones move to their next
// occurrence after now, so a reminder missed while bodi was down is sent
// once (marked late), not once per missed occurrence.
func (m *Module) Dispatch(ctx context.Context) error {
	if m.notify == nil {
		return errors.New("no notifier")
	}
	now := m.now()
	rows, err := m.q.Due(ctx, utc(now))
	if err != nil {
		return err
	}
	var errs []error
	for _, r := range rows {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := m.fire(ctx, r, now); err != nil {
			errs = append(errs, fmt.Errorf("reminder %d: %w", r.ID, err))
		}
	}
	if err := m.dispatchFirings(ctx, now); err != nil {
		errs = append(errs, err)
	}
	return errors.Join(errs...)
}

func (m *Module) fire(ctx context.Context, r remindersdb.Reminder, now time.Time) error {
	due, err := time.Parse(tsLayout, r.DueAt)
	if err != nil {
		return m.fail(ctx, r, err)
	}
	rule, err := parseRepeat(r.RepeatJson)
	if err != nil {
		return m.fail(ctx, r, err)
	}
	text := m.text(ctx, r, "", false)
	if now.Sub(due) > lateAfter {
		text += fmt.Sprintf("\n(late: this was due %s)", m.fmtTime(due, now))
	}
	if r.FollowUpTimes != 0 {
		text += m.hint()
	}
	sent, err := m.notify(ctx, r.ConversationID, r.PersonID, text)
	if err != nil {
		if errors.Is(err, module.ErrNotAllowed) || now.Sub(due) > giveUpAfter {
			return m.fail(ctx, r, err)
		}
		return err // transport trouble: retried on the next run
	}
	status, next := "done", r.DueAt
	var nextDue time.Time
	if rule != nil {
		anchor, _ := time.Parse(tsLayout, r.AnchorAt)
		nextDue = rule.Next(anchor, now, m.loc)
		status, next = "pending", utc(nextDue)
	}
	fired := utc(now)
	followUp := m.nextFollowUp(r, 0, now, nextDue)
	kind := ""
	if followUp != nil {
		kind = kindFollowUp
	}
	err = m.tx(ctx, func(q *remindersdb.Queries) error {
		// Not checking the row count: if the reminder was edited while
		// this was being sent, the edit wins, but the message still went.
		if _, err := q.MarkFired(ctx, remindersdb.MarkFiredParams{
			Status: status, DueAt: next, LastFiredAt: &fired, UpdatedAt: m.st.TS(), ID: r.ID, FiredDueAt: r.DueAt,
		}); err != nil {
			return err
		}
		if err := q.DropFollowUps(ctx, remindersdb.DropFollowUpsParams{UpdatedAt: m.st.TS(), ReminderID: r.ID}); err != nil {
			return err
		}
		fid, err := q.InsertFiring(ctx, remindersdb.InsertFiringParams{ReminderID: r.ID, FiredAt: fired, NextAt: followUp, NextKind: kind, UpdatedAt: m.st.TS()})
		if err != nil {
			return err
		}
		return m.link(ctx, q, sent, fid)
	})
	if err != nil {
		return err
	}
	m.log.Info("reminder sent", "id", r.ID, "person", r.PersonID, "conversation", r.ConversationID, "next", next, "status", status, "follow_up", deref(followUp))
	return nil
}

func (m *Module) fail(ctx context.Context, r remindersdb.Reminder, cause error) error {
	m.log.Warn("reminder failed; giving up", "id", r.ID, "conversation", r.ConversationID, "err", cause)
	return m.q.MarkFailed(ctx, remindersdb.MarkFailedParams{Error: cause.Error(), UpdatedAt: m.st.TS(), ID: r.ID})
}

// start resolves the first occurrence. A repeating reminder may start in
// the past ("every day at 07:30" said in the afternoon, given as today
// 07:30): its anchor stays there and it first fires at the next occurrence.
// With weekdays, it starts on the first matching day.
func (m *Module) start(w whenArgs, rule *Repeat, now time.Time) (anchor, due time.Time, err error) {
	anchor, err = m.parseWhen(w.At, w.In, now, rule != nil)
	if err != nil || rule == nil {
		return anchor, anchor, err
	}
	from := now
	if anchor.After(now) {
		from = anchor
	}
	return anchor, rule.Next(anchor, from.Add(-time.Second), m.loc), nil
}

// parseWhen turns exactly one of at (local date-time) and in (a duration
// from now) into a due time no earlier than now.
func (m *Module) parseWhen(at, in string, now time.Time, allowPast bool) (time.Time, error) {
	at, in = strings.TrimSpace(at), strings.TrimSpace(in)
	var due time.Time
	switch {
	case at != "" && in != "":
		return time.Time{}, errors.New("give either at or in, not both")
	case at != "":
		t, err := parseLocal(at, m.loc)
		if err != nil {
			return time.Time{}, err
		}
		due = t
	case in != "":
		d, err := parseDuration(in)
		if err != nil {
			return time.Time{}, err
		}
		if d <= 0 {
			return time.Time{}, errors.New("in must be a positive duration")
		}
		due = now.Add(d).Truncate(time.Second)
	default:
		return time.Time{}, errors.New("give a time: at (YYYY-MM-DDTHH:MM) or in (e.g. 20m)")
	}
	if due.Sub(now) > maxAhead {
		return time.Time{}, errors.New("that's more than 5 years ahead")
	}
	if allowPast {
		return due, nil
	}
	if due.Before(now.Add(-time.Minute)) {
		return time.Time{}, fmt.Errorf("%s is in the past; it's now %s", m.fmtTime(due, now), now.In(m.loc).Format("Mon 2 Jan 2006 15:04"))
	}
	if due.Before(now) {
		due = now // "at 14:05" said at 14:05:30
	}
	return due, nil
}

var localLayouts = []string{"2006-01-02T15:04", "2006-01-02T15:04:05", "2006-01-02 15:04", "2006-01-02 15:04:05"}

func parseLocal(s string, loc *time.Location) (time.Time, error) {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	for _, l := range localLayouts {
		if t, err := time.ParseInLocation(l, s, loc); err == nil {
			return t, nil
		}
	}
	if _, err := time.Parse("2006-01-02", s); err == nil {
		return time.Time{}, fmt.Errorf("at %q has no time of day; use YYYY-MM-DDTHH:MM", s)
	}
	return time.Time{}, fmt.Errorf("at %q: want a local date and time, YYYY-MM-DDTHH:MM", s)
}

// parseDuration accepts Go durations plus days and weeks and spelled-out
// units: "20m", "1h30m", "2d", "1w", "90 minutes", "2 days 3 hours".
func parseDuration(s string) (time.Duration, error) {
	bad := fmt.Errorf("in %q: want a duration like 20m, 1h30m, 2d or 1w", s)
	var total time.Duration
	rest := strings.ToLower(strings.ReplaceAll(s, " ", ""))
	if rest == "" {
		return 0, bad
	}
	for rest != "" {
		i := 0
		for i < len(rest) && (rest[i] >= '0' && rest[i] <= '9' || rest[i] == '.') {
			i++
		}
		j := i
		for j < len(rest) && rest[j] >= 'a' && rest[j] <= 'z' {
			j++
		}
		if i == 0 || j == i {
			return 0, bad
		}
		var n float64
		if _, err := fmt.Sscanf(rest[:i], "%g", &n); err != nil {
			return 0, bad
		}
		var unit time.Duration
		switch strings.TrimSuffix(rest[i:j], "s") {
		case "w", "wk", "week":
			unit = 7 * 24 * time.Hour
		case "d", "day":
			unit = 24 * time.Hour
		case "h", "hr", "hour":
			unit = time.Hour
		case "m", "min", "minute":
			unit = time.Minute
		case "", "sec", "second": // "s" was trimmed to ""
			unit = time.Second
		default:
			return 0, bad
		}
		total += time.Duration(n * float64(unit))
		rest = rest[j:]
	}
	return total, nil
}

func cleanText(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > 1000 {
		return "", errors.New("the reminder text must be 1..1000 characters")
	}
	return s, nil
}

// describe is what tools echo back, so the model (and the person) can see
// how the request was understood: `at Mon 7 Dec 2026 09:00 (in 14 h 30
// min), repeating every week on Mon`.
func (m *Module) describe(due time.Time, rule *Repeat, now time.Time) string {
	s := "at " + due.In(m.loc).Format("Mon 2 Jan 2006 15:04") + " (" + relative(due.Sub(now)) + ")"
	if rule != nil {
		s += ", repeating " + rule.String()
	}
	return s
}

func (m *Module) describeWhen(r remindersdb.Reminder, now time.Time) string {
	due, _ := time.Parse(tsLayout, r.DueAt)
	s := m.fmtTime(due, now)
	if rule, err := parseRepeat(r.RepeatJson); err == nil && rule != nil {
		s += ", " + rule.String()
	}
	return s
}

// fmtTime is a short local time: "15:04" today, "Mon 7 Dec 09:00" this
// year, with the year otherwise.
func (m *Module) fmtTime(t, now time.Time) string {
	l, n := t.In(m.loc), now.In(m.loc)
	switch {
	case l.YearDay() == n.YearDay() && l.Year() == n.Year():
		return "today " + l.Format("15:04")
	case l.Year() == n.Year():
		return l.Format("Mon 2 Jan 15:04")
	default:
		return l.Format("Mon 2 Jan 2006 15:04")
	}
}

func relative(d time.Duration) string {
	if d < time.Minute {
		return "now"
	}
	d = d.Round(time.Minute)
	days, hours, mins := int(d/(24*time.Hour)), int(d%(24*time.Hour)/time.Hour), int(d%time.Hour/time.Minute)
	var parts []string
	if days > 0 {
		parts = append(parts, plural(days, "day"))
	}
	if hours > 0 && days < 7 {
		parts = append(parts, plural(hours, "hour"))
	}
	if mins > 0 && days == 0 {
		parts = append(parts, plural(mins, "minute"))
	}
	return "in " + strings.Join(parts, " ")
}

func plural(n int, unit string) string {
	if n == 1 {
		return "1 " + unit
	}
	return fmt.Sprintf("%d %ss", n, unit)
}

func utc(t time.Time) string { return t.UTC().Format(tsLayout) }

func b2i(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
