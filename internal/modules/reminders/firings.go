package reminders

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/arnarg/bodi/internal/chat"
	"github.com/arnarg/bodi/internal/module"
	"github.com/arnarg/bodi/internal/modules/reminders/remindersdb"
)

// A firing is one time a reminder was sent. What happens after belongs to
// the firing, not the reminder, so snoozing a repeating reminder never
// moves its schedule:
//
//   - outcome: open, done (👍, reminders.done) or dismissed (👎). Only an
//     open firing sends anything more.
//   - next_at/next_kind: a snooze (😴, reminders.snooze) or the next
//     follow-up of a reminder with follow-ups; or, with no next_at, a
//     follow-up awaiting a read receipt for the last message.
//   - follow_ups_sent: how many follow-ups went out, up to the reminder's
//     follow_up_times.
const (
	kindSnooze       = "snooze"
	kindFollowUp     = "follow_up"
	kindAwaitingRead = "awaiting_read"

	outcomeOpen      = "open"
	outcomeDone      = "done"
	outcomeDismissed = "dismissed"
	actionSnooze     = "snooze"
)

// reactionAction maps a reaction to what it does to a firing: done,
// dismissed, snooze, or "" (ignored). Skin tones and emoji presentation
// selectors don't matter.
func reactionAction(emoji string) string {
	e := chat.BaseEmoji(emoji)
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
		n := m.snoozedNotice(ctx, r, until, now)
		if n.Earlier, err = m.q.FiringNotices(ctx, f.ID); err != nil {
			return err
		}
		sent, err := m.notify(ctx, r.ConversationID, r.PersonID, n)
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

// OnRead implements module.ReadHandler. A follow-up that came due while
// the firing's last message was unread goes out follow-up-after the read
// (or not at all, if that's too late).
func (m *Module) OnRead(ctx context.Context, rd module.Read) error {
	f, err := m.q.FiringByNotice(ctx, rd.NoticeID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	} else if err != nil {
		return err
	}
	r, err := m.q.GetReminderByID(ctx, f.ReminderID)
	if err != nil {
		return err
	}
	if r.PersonID != rd.Person.ID {
		return nil // core checks this too
	}
	now := m.now()
	readAt := utc(now)
	if err := m.q.MarkMessageRead(ctx, remindersdb.MarkMessageReadParams{ReadAt: &readAt, NoticeID: rd.NoticeID}); err != nil {
		return err
	}
	if f.Outcome != outcomeOpen || f.NextKind != kindAwaitingRead {
		return nil
	}
	last, err := m.q.LatestFiringMessage(ctx, f.ID)
	if err != nil {
		return err
	}
	if last.NoticeID != rd.NoticeID && last.ReadAt == nil {
		return nil // an older message; the newest is still unread
	}
	var next *string
	kind := ""
	if firedAt, _ := time.Parse(tsLayout, f.FiredAt); now.Sub(firedAt) <= firedWindow {
		if next = m.nextFollowUp(r, f.FollowUpsSent, now, pendingDue(r)); next != nil {
			kind = kindFollowUp
		}
	}
	if _, err := m.q.ReleaseFollowUp(ctx, remindersdb.ReleaseFollowUpParams{NextAt: next, NextKind: kind, UpdatedAt: m.st.TS(), ID: f.ID}); err != nil {
		return err
	}
	m.log.Info("reminder follow-up released by read receipt", "id", r.ID, "firing", f.ID, "next", deref(next))
	return nil
}

// unread reports whether the firing's last message hasn't been read by
// someone who sends read receipts, so a follow-up now would stack on it.
// Without recent receipts from the person (turned off, or a transport
// without them), nothing is held.
func (m *Module) unread(ctx context.Context, r remindersdb.Reminder, firingID int64, now time.Time) (bool, error) {
	last, err := m.q.LatestFiringMessage(ctx, firingID)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	} else if err != nil || last.ReadAt != nil {
		return false, err
	}
	since := utc(now.Add(-receiptsWindow))
	return m.q.SendsReadReceipts(ctx, remindersdb.SendsReadReceiptsParams{PersonID: r.PersonID, ReadAt: &since})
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

// resend sends a firing's snooze or follow-up, and schedules its next
// follow-up if it has any left (after a snooze too: the count goes on).
// A follow-up whose last message is still unread waits for the read.
func (m *Module) resend(ctx context.Context, f remindersdb.Firing, now time.Time) error {
	r, err := m.q.GetReminderByID(ctx, f.ReminderID)
	if err != nil {
		return err
	}
	isFollowUp := f.NextKind == kindFollowUp
	if isFollowUp {
		if held, err := m.unread(ctx, r, f.ID, now); err != nil {
			return err
		} else if held {
			if _, err := m.q.HoldFollowUp(ctx, remindersdb.HoldFollowUpParams{UpdatedAt: m.st.TS(), ID: f.ID, DueNextAt: f.NextAt}); err != nil {
				return err
			}
			m.log.Info("reminder follow-up held until the last message is read", "id", r.ID, "firing", f.ID)
			return nil
		}
	}
	count := f.FollowUpsSent
	if isFollowUp {
		count++
	}
	var next *string
	kind := ""
	if next = m.nextFollowUp(r, count, now, pendingDue(r)); next != nil {
		kind = kindFollowUp
	}
	due, _ := time.Parse(tsLayout, deref(f.NextAt))
	firedAt, _ := time.Parse(tsLayout, f.FiredAt)
	// No reaction hint: the reminder itself had it.
	n := m.reminderNotice(ctx, r, reminderMsg{
		kind: f.NextKind, last: isFollowUp && next == nil && m.followUpTimes(r) > 1,
		nudge: count, of: m.followUpTimes(r),
		due: due, firedAt: firedAt, now: now,
	})
	if n.Earlier, err = m.q.FiringNotices(ctx, f.ID); err != nil {
		return err
	}
	sent, err := m.notify(ctx, r.ConversationID, r.PersonID, n)
	if err != nil {
		if errors.Is(err, module.ErrNotAllowed) || now.Sub(due) > giveUpAfter {
			m.log.Warn("reminder resend failed; giving up", "id", r.ID, "firing", f.ID, "kind", f.NextKind, "err", err)
			_, err := m.q.MarkFiringSent(ctx, remindersdb.MarkFiringSentParams{
				FollowUpsSent: f.FollowUpsSent, UpdatedAt: m.st.TS(), ID: f.ID, SentNextAt: f.NextAt,
			})
			return err
		}
		return err // transport trouble: retried on the next run
	}
	err = m.tx(ctx, func(q *remindersdb.Queries) error {
		if _, err := q.MarkFiringSent(ctx, remindersdb.MarkFiringSentParams{
			NextAt: next, NextKind: kind, FollowUpsSent: count, UpdatedAt: m.st.TS(), ID: f.ID, SentNextAt: f.NextAt,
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

// nextFollowUp is when to send the next follow-up of a firing that has
// had sent of them, counting from from (the last message), or nil if
// there is none:
//   - the reminder has no follow-ups left;
//   - it would land in quiet hours: the first follow-up waits until they
//     end, a later one ends the sequence (no nagging through the night);
//   - it would come at or after the reminder's next occurrence (nextDue;
//     zero if none).
func (m *Module) nextFollowUp(r remindersdb.Reminder, sent int64, from, nextDue time.Time) *string {
	if sent >= m.followUpTimes(r) {
		return nil
	}
	at := from.Add(m.followUpEvery(r))
	if after := m.quiet.after(at, m.loc); !after.Equal(at) {
		if sent > 0 {
			return nil
		}
		at = after
	}
	if !nextDue.IsZero() && !at.Before(nextDue) {
		return nil
	}
	s := utc(at)
	return &s
}

// followUpTimes is how many follow-ups a firing gets. In a group it's at
// most one (add and update refuse more; this guards older rows).
func (m *Module) followUpTimes(r remindersdb.Reminder) int64 {
	if strings.HasPrefix(r.ConversationID, "group:") {
		return min(r.FollowUpTimes, 1)
	}
	return r.FollowUpTimes
}

// followUpEvery is the gap before each follow-up.
func (m *Module) followUpEvery(r remindersdb.Reminder) time.Duration {
	if r.FollowUpAfterS > 0 {
		return time.Duration(r.FollowUpAfterS) * time.Second
	}
	return m.followUpAfter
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

// reminderMsg is one message of a firing.
type reminderMsg struct {
	kind    string // "" (the reminder going off), kindSnooze or kindFollowUp
	last    bool   // the last of several follow-ups
	nudge   int64  // which follow-up this is, counting from 1
	of      int64  // how many follow-ups the firing gets at most
	hint    bool   // end with how to react (only the reminder itself)
	due     time.Time
	firedAt time.Time // when the reminder went off (snoozes and follow-ups)
	now     time.Time
}

// reminderNotice is a reminder, snoozed reminder or follow-up: phrased in
// the bot's voice when core can, else the plain text.
func (m *Module) reminderNotice(ctx context.Context, r remindersdb.Reminder, msg reminderMsg) module.Notice {
	name := m.personName(ctx, r)
	late := ""
	if msg.now.Sub(msg.due) > lateAfter {
		late = fmt.Sprintf("\n(late: this was due %s)", m.fmtTime(msg.due, msg.now))
	}
	suffix := ""
	if msg.hint {
		suffix = m.hint()
	}
	n := module.Notice{
		Text:   m.text(ctx, r, msg.kind, msg.last) + late + suffix,
		Prefix: "⏰ ",
		Suffix: suffix,
	}
	what := fmt.Sprintf("%q", r.Body)
	switch msg.kind {
	case kindFollowUp:
		n.Phrase = fmt.Sprintf("Nudge %s again about their reminder %s: it went off %s and they haven't said it's done.",
			name, what, m.fmtTime(msg.firedAt, msg.now))
		switch {
		case msg.last:
			n.Phrase += fmt.Sprintf(" This is your last nudge about it (%d of %d); say so.", msg.nudge, msg.of)
		case msg.of > 1:
			n.Phrase += fmt.Sprintf(" This is nudge %d of at most %d.", msg.nudge, msg.of)
		}
	case kindSnooze:
		n.Phrase = fmt.Sprintf("%s snoozed their reminder %s and it's time now: remind them again.", name, what)
	default:
		n.Phrase = fmt.Sprintf("Remind %s of what they asked you to remind them of, in their words: %s.", name, what)
		if rule, err := parseRepeat(r.RepeatJson); err == nil && rule != nil {
			n.Phrase += " It repeats " + rule.String() + "."
		}
	}
	if late != "" {
		n.Phrase += fmt.Sprintf(" It was due %s; it's late because you were offline, so say it's late.", m.fmtTime(msg.due, msg.now))
	}
	return n
}

// snoozedNotice confirms a snooze by reaction.
func (m *Module) snoozedNotice(ctx context.Context, r remindersdb.Reminder, until, now time.Time) module.Notice {
	text := "💤 Snoozed until " + m.fmtTime(until, now)
	if name := m.groupName(ctx, r); name != "" {
		text = "💤 " + name + ": snoozed until " + m.fmtTime(until, now)
	}
	return module.Notice{
		Text: text,
		Phrase: fmt.Sprintf("%s reacted to snooze their reminder %q. Confirm briefly that you'll remind them again %s (%s).",
			m.personName(ctx, r), r.Body, relative(until.Sub(now)), m.fmtTime(until, now)),
	}
}

// personName is the reminder's owner, for the model.
func (m *Module) personName(ctx context.Context, r remindersdb.Reminder) string {
	if p, ok, _ := m.st.PersonByID(ctx, r.PersonID); ok {
		return p.Name
	}
	return "the person"
}

// text is a reminder message in plain words, sent when it can't be
// phrased: "⏰ <text>", or for a follow-up "⏰ Still to do: <text>" ("Still
// to do (last nudge)" for the last of several). In a group it names the
// person.
func (m *Module) text(ctx context.Context, r remindersdb.Reminder, kind string, last bool) string {
	name := m.groupName(ctx, r)
	lastNote := ""
	if last {
		lastNote = " (last nudge)"
	}
	switch {
	case kind == kindFollowUp && name != "":
		return "⏰ " + name + ", still to do" + lastNote + ": " + r.Body
	case kind == kindFollowUp:
		return "⏰ Still to do" + lastNote + ": " + r.Body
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

// hint ends the first message of a reminder with follow-ups: how to stop
// them. Snoozes and follow-ups leave it out; reactions to them work all
// the same.
func (m *Module) hint() string {
	return "\n(👍 when it's done, 😴 to snooze it for " + spokenDuration(m.snooze) + ")"
}

// spokenDuration is "an hour", "30 minutes", "1 hour 30 minutes".
func spokenDuration(d time.Duration) string {
	if d == time.Hour {
		return "an hour"
	}
	return strings.TrimPrefix(relative(d), "in ")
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
