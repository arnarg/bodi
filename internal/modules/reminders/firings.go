package reminders

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/arnarg/bodi/internal/module"
	"github.com/arnarg/bodi/internal/modules/reminders/remindersdb"
)

// A firing is one time a reminder was sent. What happens after belongs to
// the firing, not the reminder, so snoozing a repeating reminder never
// moves its schedule:
//
//   - outcome: open, done (👍, reminders.done) or dismissed (👎). Only an
//     open firing sends anything more.
//   - next_at/next_kind: a snooze (😴, reminders.snooze) or the one
//     follow-up of a reminder with follow_up set.
const (
	kindSnooze   = "snooze"
	kindFollowUp = "follow_up"

	outcomeOpen      = "open"
	outcomeDone      = "done"
	outcomeDismissed = "dismissed"
	actionSnooze     = "snooze"
)

// reactionAction maps a reaction to what it does to a firing: done,
// dismissed, snooze, or "" (ignored). Skin tones and emoji presentation
// selectors don't matter.
func reactionAction(emoji string) string {
	e := strings.Map(func(r rune) rune {
		if r == '️' || r >= 0x1F3FB && r <= 0x1F3FF {
			return -1
		}
		return r
	}, strings.TrimSpace(emoji))
	switch e {
	case "👍", "✅", "✔", "☑", "❤", "👌", "💪":
		return outcomeDone
	case "😴", "💤", "⏰", "⏳":
		return actionSnooze
	case "👎", "❌", "✖":
		return outcomeDismissed
	}
	return ""
}

// OnReaction implements module.ReactionHandler. Core only passes on
// reactions to this module's own messages from the person they were for.
func (m *Module) OnReaction(ctx context.Context, rx module.Reaction) error {
	act := reactionAction(rx.Emoji)
	if act == "" {
		return nil
	}
	f, err := m.q.FiringByNotice(ctx, rx.NoticeID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil // a message from before firings were recorded
	} else if err != nil {
		return err
	}
	r, err := m.q.GetReminderByID(ctx, f.ReminderID)
	if err != nil {
		return err
	}
	if r.PersonID != rx.Person.ID {
		return nil // core checks this too
	}
	now := m.now()
	switch {
	case rx.Removed:
		// Taking back 👍 or 👎 reopens the firing; a snooze or follow-up
		// it still has goes out as planned. Taking back 😴 does nothing.
		if act != actionSnooze && f.Outcome == act {
			if _, err := m.q.SetOutcome(ctx, remindersdb.SetOutcomeParams{Outcome: outcomeOpen, UpdatedAt: m.st.TS(), ID: f.ID}); err != nil {
				return err
			}
			m.log.Info("reminder reopened by reaction", "id", r.ID, "firing", f.ID)
		}
		return nil
	case act == actionSnooze:
		until := now.Add(m.snooze).Truncate(time.Second)
		if err := m.schedule(ctx, f.ID, until, kindSnooze); err != nil {
			return err
		}
		m.log.Info("reminder snoozed by reaction", "id", r.ID, "firing", f.ID, "until", utc(until))
		text := "💤 Snoozed until " + m.fmtTime(until, now)
		if name := m.groupName(ctx, r); name != "" {
			text = "💤 " + name + ": snoozed until " + m.fmtTime(until, now)
		}
		sent, err := m.notify(ctx, r.ConversationID, r.PersonID, text)
		if err != nil {
			return fmt.Errorf("snoozed, but the confirmation wasn't sent: %w", err)
		}
		return m.link(ctx, m.q, sent, f.ID)
	default:
		if _, err := m.q.SetOutcome(ctx, remindersdb.SetOutcomeParams{Outcome: act, UpdatedAt: m.st.TS(), ID: f.ID}); err != nil {
			return err
		}
		m.log.Info("reminder acknowledged by reaction", "id", r.ID, "firing", f.ID, "outcome", act)
		return nil
	}
}

// dispatchFirings sends the snoozes and follow-ups that are due.
func (m *Module) dispatchFirings(ctx context.Context, now time.Time) error {
	cutoff := utc(now)
	rows, err := m.q.DueFirings(ctx, &cutoff)
	if err != nil {
		return err
	}
	var errs []error
	for _, f := range rows {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := m.resend(ctx, f, now); err != nil {
			errs = append(errs, fmt.Errorf("reminder %d firing %d: %w", f.ReminderID, f.ID, err))
		}
	}
	return errors.Join(errs...)
}

// resend sends a firing's snooze or follow-up. After a snooze, the
// follow-up (if the reminder has one and it wasn't sent yet) is scheduled
// from then.
func (m *Module) resend(ctx context.Context, f remindersdb.Firing, now time.Time) error {
	r, err := m.q.GetReminderByID(ctx, f.ReminderID)
	if err != nil {
		return err
	}
	due, _ := time.Parse(tsLayout, deref(f.NextAt))
	text := m.text(ctx, r, f.NextKind)
	if now.Sub(due) > lateAfter {
		text += fmt.Sprintf("\n(late: this was due %s)", m.fmtTime(due, now))
	}
	if r.FollowUp != 0 {
		text += m.hint()
	}
	followedUp := f.FollowedUp
	var next *string
	kind := ""
	if f.NextKind == kindFollowUp {
		followedUp = 1
	} else if followedUp == 0 {
		if next = m.followUpAt(r, now, pendingDue(r)); next != nil {
			kind = kindFollowUp
		}
	}
	sent, err := m.notify(ctx, r.ConversationID, r.PersonID, text)
	if err != nil {
		if errors.Is(err, module.ErrNotAllowed) || now.Sub(due) > giveUpAfter {
			m.log.Warn("reminder resend failed; giving up", "id", r.ID, "firing", f.ID, "kind", f.NextKind, "err", err)
			_, err := m.q.MarkFiringSent(ctx, remindersdb.MarkFiringSentParams{
				FollowedUp: f.FollowedUp, UpdatedAt: m.st.TS(), ID: f.ID, SentNextAt: f.NextAt,
			})
			return err
		}
		return err // transport trouble: retried on the next run
	}
	err = m.tx(ctx, func(q *remindersdb.Queries) error {
		if _, err := q.MarkFiringSent(ctx, remindersdb.MarkFiringSentParams{
			NextAt: next, NextKind: kind, FollowedUp: followedUp, UpdatedAt: m.st.TS(), ID: f.ID, SentNextAt: f.NextAt,
		}); err != nil {
			return err
		}
		return m.link(ctx, q, sent, f.ID)
	})
	if err != nil {
		return err
	}
	m.log.Info("reminder resent", "id", r.ID, "firing", f.ID, "kind", f.NextKind, "next", deref(next))
	return nil
}

// followUpAt is when to follow up a firing sent at from, or nil: when the
// reminder has no follow-up, or when it would come at or after the
// reminder's next occurrence (nextDue; zero if none).
func (m *Module) followUpAt(r remindersdb.Reminder, from, nextDue time.Time) *string {
	if r.FollowUp == 0 {
		return nil
	}
	at := m.quiet.after(from.Add(m.followUpAfter), m.loc)
	if !nextDue.IsZero() && !at.Before(nextDue) {
		return nil
	}
	s := utc(at)
	return &s
}

// pendingDue is the reminder's next occurrence, or zero if it has none.
func pendingDue(r remindersdb.Reminder) time.Time {
	if r.Status != "pending" {
		return time.Time{}
	}
	due, _ := time.Parse(tsLayout, r.DueAt)
	return due
}

func (m *Module) schedule(ctx context.Context, firingID int64, at time.Time, kind string) error {
	next := utc(at)
	_, err := m.q.ScheduleFiring(ctx, remindersdb.ScheduleFiringParams{NextAt: &next, NextKind: kind, UpdatedAt: m.st.TS(), ID: firingID})
	return err
}

// link records that a message belongs to a firing, so reactions to it
// find the firing.
func (m *Module) link(ctx context.Context, q *remindersdb.Queries, sent module.Sent, firingID int64) error {
	if sent.NoticeID == 0 {
		return nil
	}
	return q.InsertFiringMessage(ctx, remindersdb.InsertFiringMessageParams{NoticeID: sent.NoticeID, FiringID: firingID})
}

// text is a reminder message: "⏰ <text>", or for a follow-up "⏰ Still to
// do: <text>". In a group it names the person.
func (m *Module) text(ctx context.Context, r remindersdb.Reminder, kind string) string {
	name := m.groupName(ctx, r)
	switch {
	case kind == kindFollowUp && name != "":
		return "⏰ " + name + ", still to do: " + r.Body
	case kind == kindFollowUp:
		return "⏰ Still to do: " + r.Body
	case name != "":
		return "⏰ " + name + ": " + r.Body
	default:
		return "⏰ " + r.Body
	}
}

// groupName is the reminder's owner when it fires in a group, else "".
func (m *Module) groupName(ctx context.Context, r remindersdb.Reminder) string {
	if !strings.HasPrefix(r.ConversationID, "group:") {
		return ""
	}
	if p, ok, _ := m.st.PersonByID(ctx, r.PersonID); ok {
		return p.Name
	}
	return ""
}

// hint ends messages of reminders with a follow-up.
func (m *Module) hint() string { return "\n👍 done · 😴 snooze " + shortDuration(m.snooze) }

func shortDuration(d time.Duration) string {
	h, mins := int(d/time.Hour), int(d%time.Hour/time.Minute)
	switch {
	case h > 0 && mins > 0:
		return fmt.Sprintf("%dh%dm", h, mins)
	case h > 0:
		return fmt.Sprintf("%dh", h)
	default:
		return fmt.Sprintf("%dm", mins)
	}
}

// quietHours is a daily window in which follow-ups wait. from == to means
// none.
type quietHours struct{ from, to int } // minutes after midnight

func parseQuietHours(s string) (quietHours, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return quietHours{}, nil
	}
	bad := fmt.Errorf("quiet_hours %q: want HH:MM-HH:MM, e.g. 22:00-08:00", s)
	a, b, ok := strings.Cut(s, "-")
	if !ok {
		return quietHours{}, bad
	}
	from, err1 := time.Parse("15:04", strings.TrimSpace(a))
	to, err2 := time.Parse("15:04", strings.TrimSpace(b))
	if err1 != nil || err2 != nil || from.Equal(to) {
		return quietHours{}, bad
	}
	return quietHours{from.Hour()*60 + from.Minute(), to.Hour()*60 + to.Minute()}, nil
}

// after returns t, or the end of the quiet window t falls in.
func (q quietHours) after(t time.Time, loc *time.Location) time.Time {
	if q.from == q.to {
		return t
	}
	l := t.In(loc)
	min := l.Hour()*60 + l.Minute()
	in := min >= q.from && min < q.to
	if q.from > q.to { // crosses midnight
		in = min >= q.from || min < q.to
	}
	if !in {
		return t
	}
	end := time.Date(l.Year(), l.Month(), l.Day(), q.to/60, q.to%60, 0, 0, loc)
	if !end.After(l) {
		end = time.Date(l.Year(), l.Month(), l.Day()+1, q.to/60, q.to%60, 0, 0, loc)
	}
	return end
}

func (m *Module) tx(ctx context.Context, fn func(q *remindersdb.Queries) error) error {
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	if err := fn(m.q.WithTx(tx)); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}
