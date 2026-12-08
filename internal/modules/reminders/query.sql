-- name: InsertReminder :one
INSERT INTO reminders (person_id, conversation_id, profile, body, due_at, anchor_at, repeat_json, follow_up_times, follow_up_after_s, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING id;

-- name: GetReminder :one
SELECT * FROM reminders WHERE person_id = ? AND id = ?;

-- Not person-scoped: for dispatch and reactions (whose person core checked).
-- name: GetReminderByID :one
SELECT * FROM reminders WHERE id = ?;

-- name: PendingForPerson :many
SELECT * FROM reminders WHERE person_id = ? AND status = 'pending' ORDER BY due_at, id;

-- name: CountPending :one
SELECT COUNT(*) FROM reminders WHERE person_id = ? AND status = 'pending';

-- name: Due :many
SELECT * FROM reminders WHERE status = 'pending' AND due_at <= ? ORDER BY due_at, id LIMIT 50;

-- name: UpdateReminder :execrows
UPDATE reminders SET body = ?, due_at = ?, anchor_at = ?, repeat_json = ?, status = 'pending', error = '', updated_at = ?
WHERE person_id = ? AND id = ? AND status IN ('pending', 'done');

-- name: CancelReminder :execrows
UPDATE reminders SET status = 'cancelled', updated_at = ?
WHERE person_id = ? AND id = ? AND status = 'pending';

-- Guarded by the due time that fired, so an edit made meanwhile wins.
-- name: MarkFired :execrows
UPDATE reminders SET status = ?, due_at = ?, fired_count = fired_count + 1, last_fired_at = ?, updated_at = ?
WHERE id = ? AND status = 'pending' AND due_at = sqlc.arg(fired_due_at);

-- name: MarkFailed :exec
UPDATE reminders SET status = 'failed', error = ?, updated_at = ? WHERE id = ? AND status = 'pending';

-- name: SetFollowUp :execrows
UPDATE reminders SET follow_up_times = ?, follow_up_after_s = ?, updated_at = ?
WHERE person_id = ? AND id = ? AND status IN ('pending', 'done');

-- firings ------------------------------------------------

-- name: InsertFiring :one
INSERT INTO firings (reminder_id, fired_at, next_at, next_kind, updated_at)
VALUES (?, ?, ?, ?, ?)
RETURNING id;

-- name: InsertFiringMessage :exec
INSERT OR IGNORE INTO firing_messages (notice_id, firing_id) VALUES (?, ?);

-- name: FiringByNotice :one
SELECT firings.* FROM firings
JOIN firing_messages ON firing_messages.firing_id = firings.id
WHERE firing_messages.notice_id = ?;

-- The latest firing of one of a person's reminders.
-- name: LatestFiring :one
SELECT firings.* FROM firings
JOIN reminders ON reminders.id = firings.reminder_id
WHERE reminders.person_id = ? AND firings.reminder_id = ?
ORDER BY firings.id DESC LIMIT 1;

-- Recent firings and those with something still scheduled, newest first.
-- name: RecentFirings :many
SELECT firings.*, reminders.body FROM firings
JOIN reminders ON reminders.id = firings.reminder_id
WHERE reminders.person_id = ? AND (firings.fired_at >= ? OR (firings.next_at IS NOT NULL AND firings.outcome = 'open'))
ORDER BY firings.id DESC LIMIT 10;

-- name: DueFirings :many
SELECT * FROM firings
WHERE outcome = 'open' AND next_at IS NOT NULL AND next_at <= ?
ORDER BY next_at, id LIMIT 50;

-- name: SetOutcome :execrows
UPDATE firings SET outcome = ?, updated_at = ? WHERE id = ?;

-- Schedules a snooze or follow-up; reopens a firing marked done.
-- name: ScheduleFiring :execrows
UPDATE firings SET outcome = 'open', next_at = ?, next_kind = ?, updated_at = ? WHERE id = ?;

-- Guarded by the time that was due, so a change made meanwhile wins.
-- name: MarkFiringSent :execrows
UPDATE firings SET next_at = ?, next_kind = ?, follow_ups_sent = ?, updated_at = ?
WHERE id = ? AND outcome = 'open' AND next_at = sqlc.arg(sent_next_at);

-- A follow-up that came due while the last message is unread waits for
-- the read receipt. Guarded like MarkFiringSent.
-- name: HoldFollowUp :execrows
UPDATE firings SET next_at = NULL, next_kind = 'awaiting_read', updated_at = ?
WHERE id = ? AND outcome = 'open' AND next_kind = 'follow_up' AND next_at = sqlc.arg(due_next_at);

-- Schedules (or, with a NULL time, drops) a follow-up that waited for a
-- read receipt.
-- name: ReleaseFollowUp :execrows
UPDATE firings SET next_at = ?, next_kind = ?, updated_at = ?
WHERE id = ? AND outcome = 'open' AND next_kind = 'awaiting_read';

-- A new firing, or turning follow-ups off, drops the pending follow-ups
-- of earlier firings.
-- name: DropFollowUps :exec
UPDATE firings SET next_at = NULL, next_kind = '', updated_at = ?
WHERE reminder_id = ? AND next_kind IN ('follow_up', 'awaiting_read');

-- Cancelling a reminder also drops its snoozes and follow-ups.
-- name: ClearFirings :execrows
UPDATE firings SET next_at = NULL, next_kind = '', updated_at = ?
WHERE next_kind != ''
  AND reminder_id IN (SELECT r.id FROM reminders r WHERE r.person_id = sqlc.arg(person_id) AND r.id = sqlc.arg(reminder_id));

-- read receipts ------------------------------------------------

-- name: MarkMessageRead :exec
UPDATE firing_messages SET read_at = ? WHERE notice_id = ? AND read_at IS NULL;

-- The last message sent for a firing.
-- name: LatestFiringMessage :one
SELECT * FROM firing_messages WHERE firing_id = ? ORDER BY notice_id DESC LIMIT 1;

-- Whether the person sent a read receipt for any reminder message since
-- a time, i.e. has read receipts turned on.
-- name: SendsReadReceipts :one
SELECT EXISTS (
  SELECT 1 FROM firing_messages fm
  JOIN firings f ON f.id = fm.firing_id
  JOIN reminders r ON r.id = f.reminder_id
  WHERE r.person_id = ? AND fm.read_at >= ?
) AS sends;

-- The notices sent for a firing, oldest first.
-- name: FiringNotices :many
SELECT notice_id FROM firing_messages WHERE firing_id = ? ORDER BY notice_id;
