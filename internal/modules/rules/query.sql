-- name: InsertRule :one
INSERT INTO rules (transport, conversation_id, profile, body, match_json, from_person, per_hour, added_by, status, created_at, confirmed_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING id;

-- name: GetRule :one
SELECT * FROM rules WHERE transport = ? AND conversation_id = ? AND id = ?;

-- name: ListForConversation :many
SELECT * FROM rules WHERE transport = ? AND conversation_id = ? ORDER BY id;

-- name: CountForConversation :one
SELECT COUNT(*) FROM rules WHERE transport = ? AND conversation_id = ?;

-- Active rules that can wake the bot, for the in-memory cache.
-- name: ListActiveMatching :many
SELECT * FROM rules WHERE transport = ? AND status = 'active' AND match_json IS NOT NULL ORDER BY id;

-- name: SetNotice :exec
UPDATE rules SET notice_id = ? WHERE id = ?;

-- name: RuleByNotice :one
SELECT * FROM rules WHERE notice_id = ?;

-- name: ActivateRule :execrows
UPDATE rules SET status = 'active', confirmed_at = ?, notice_id = NULL WHERE id = ? AND status = 'pending';

-- name: DeleteRule :execrows
DELETE FROM rules WHERE id = ?;

-- name: SetPerHour :execrows
UPDATE rules SET per_hour = ? WHERE id = ?;

-- name: RecordFiring :exec
UPDATE rules SET fired_count = fired_count + 1, last_fired_at = ? WHERE id = ?;

-- name: DeleteExpiredPending :execrows
DELETE FROM rules WHERE status = 'pending' AND created_at < ?;
