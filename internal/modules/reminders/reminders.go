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
)

const tsLayout = "2006-01-02T15:04:05Z" // UTC, sorts as text

// Module is the reminders module.
type Module struct {
	cfg    Config
	q      *remindersdb.Queries
	st     *store.Store
	loc    *time.Location
	notify module.Notifier
	log    *slog.Logger
	now    func() time.Time
}

// New is the module.Factory.
func New(ctx context.Context, deps module.Deps, node *yaml.Node) (module.Module, error) {
	cfg := Config{MaxPerPerson: 100}
	if err := module.Decode(node, &cfg); err != nil {
		return nil, fmt.Errorf("modules.reminders: %w", err)
	}
	if cfg.MaxPerPerson < 1 {
		return nil, errors.New("modules.reminders: max_per_person must be at least 1")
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
	return &Module{cfg: cfg, q: remindersdb.New(deps.DB), st: deps.Store, loc: loc, notify: deps.Notify, log: log, now: time.Now}, nil
}

func (m *Module) Name() string { return "reminders" }

func (m *Module) Jobs() []sched.Job {
	return []sched.Job{{Name: "reminders.dispatch", Every: checkEvery, AtStart: true, Run: m.Dispatch}}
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
- To snooze, move or change a reminder (also one that already fired), use reminders.update with its id.
`, m.loc)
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
	since := now.Add(-firedWindow).UTC().Format(tsLayout)
	fired, err := m.q.FiredSince(ctx, remindersdb.FiredSinceParams{PersonID: env.Person.ID, LastFiredAt: &since})
	if err != nil {
		return "", err
	}
	if len(fired) > 0 {
		sb.WriteString("- Recently fired (id: text, when):\n")
		for _, r := range fired {
			at, _ := time.Parse(tsLayout, deref(r.LastFiredAt))
			fmt.Fprintf(&sb, "  - %d: %s, fired %s\n", r.ID, r.Body, m.fmtTime(at, now))
		}
	}
	return sb.String(), nil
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

func (m *Module) Tools() []agent.Tool {
	return []agent.Tool{
		{
			Name:        "reminders.add",
			Description: "Set a reminder for the person you're talking to. It's sent to this chat at the given time. Give exactly one of at and in.",
			Mutates:     true,
			Parameters: json.RawMessage(`{"type":"object","properties":{
				"text":{"type":"string","description":"what to remind them of, e.g. \"take out the trash\""},` + whenSchema + `},
				"required":["text"],"additionalProperties":false}`),
			Run: m.add,
		},
		{
			Name:        "reminders.list",
			Description: "The upcoming reminders of the person you're talking to.",
			Run:         m.list,
		},
		{
			Name: "reminders.update",
			Description: "Change, snooze or move one of the person's reminders, including one that already fired. " +
				"Give at or in for a new time; omitted fields stay as they are.",
			Mutates: true,
			Parameters: json.RawMessage(`{"type":"object","properties":{
				"id":{"type":"integer"},
				"text":{"type":"string"},` + whenSchema + `,
				"stop_repeating":{"type":"boolean","description":"make a repeating reminder fire only once more"}},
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
	if n, err := m.q.CountPending(ctx, env.Person.ID); err != nil {
		return "", err
	} else if n >= int64(m.cfg.MaxPerPerson) {
		return "", fmt.Errorf("%s already has %d upcoming reminders; cancel some first", env.Person.Name, n)
	}
	ts := m.st.TS()
	id, err := m.q.InsertReminder(ctx, remindersdb.InsertReminderParams{
		PersonID: env.Person.ID, ConversationID: env.Conversation.ID, Profile: env.Profile, Body: text,
		DueAt: utc(due), AnchorAt: utc(anchor), RepeatJson: args.Repeat.marshal(), CreatedAt: ts, UpdatedAt: ts,
	})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("reminder %d set: %q %s", id, text, m.describe(due, args.Repeat, now)), nil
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
		ID     int64  `json:"id"`
		Text   string `json:"text"`
		Next   string `json:"next"`
		Repeat string `json:"repeat,omitempty"`
		Chat   string `json:"chat"`
	}
	now := m.now()
	out := make([]item, 0, len(rows))
	for _, r := range rows {
		due, _ := time.Parse(tsLayout, r.DueAt)
		it := item{ID: r.ID, Text: r.Body, Next: m.fmtTime(due, now) + " (" + relative(due.Sub(now)) + ")", Chat: "this chat"}
		if rule, err := parseRepeat(r.RepeatJson); err == nil && rule != nil {
			it.Repeat = rule.String()
		}
		if r.ConversationID != env.Conversation.ID {
			it.Chat = "another chat"
		}
		out = append(out, it)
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
	}](raw)
	if err != nil {
		return "", err
	}
	if env.Person.ID == 0 {
		return "", errNoPerson
	}
	r, err := m.q.GetReminder(ctx, remindersdb.GetReminderParams{PersonID: env.Person.ID, ID: args.ID})
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("%s has no reminder %d", env.Person.Name, args.ID)
	} else if err != nil {
		return "", err
	}
	if r.Status != "pending" && r.Status != "done" {
		return "", fmt.Errorf("reminder %d is %s; set a new one with reminders.add instead", r.ID, r.Status)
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
	return fmt.Sprintf("reminder %d updated: %q %s", r.ID, text, m.describe(due, rule, now)), nil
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
	if n == 0 {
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
	text := "⏰ " + r.Body
	if strings.HasPrefix(r.ConversationID, "group:") {
		if p, ok, _ := m.st.PersonByID(ctx, r.PersonID); ok {
			text = "⏰ " + p.Name + ": " + r.Body
		}
	}
	if now.Sub(due) > lateAfter {
		text += fmt.Sprintf("\n(late: this was due %s)", m.fmtTime(due, now))
	}
	if err := m.notify(ctx, r.ConversationID, r.PersonID, text); err != nil {
		if errors.Is(err, module.ErrNotAllowed) || now.Sub(due) > giveUpAfter {
			return m.fail(ctx, r, err)
		}
		return err // transport trouble: retried on the next run
	}
	status, next := "done", r.DueAt
	if rule != nil {
		anchor, _ := time.Parse(tsLayout, r.AnchorAt)
		status, next = "pending", utc(rule.Next(anchor, now, m.loc))
	}
	fired := utc(now)
	if _, err := m.q.MarkFired(ctx, remindersdb.MarkFiredParams{
		Status: status, DueAt: next, LastFiredAt: &fired, UpdatedAt: m.st.TS(), ID: r.ID, FiredDueAt: r.DueAt,
	}); err != nil {
		return err
	}
	m.log.Info("reminder sent", "id", r.ID, "person", r.PersonID, "conversation", r.ConversationID, "next", next, "status", status)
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

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
