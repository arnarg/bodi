-- name: InsertReminder :one
INSERT INTO reminders (person_id, conversation_id, profile, body, due_at, anchor_at, repeat_json, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING id;

-- name: GetReminder :one
SELECT * FROM reminders WHERE person_id = ? AND id = ?;

-- name: PendingForPerson :many
SELECT * FROM reminders WHERE person_id = ? AND status = 'pending' ORDER BY due_at, id;

-- name: CountPending :one
SELECT COUNT(*) FROM reminders WHERE person_id = ? AND status = 'pending';

-- name: FiredSince :many
SELECT * FROM reminders WHERE person_id = ? AND last_fired_at >= ?
ORDER BY last_fired_at DESC, id DESC LIMIT 10;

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
