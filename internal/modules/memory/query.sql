-- name: InsertMemory :one
INSERT INTO memories (scope, person_id, body, source, saved_by, conversation_id, profile, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING id;

-- Household memories, then one person's memories. Callers filter the
-- person's by conversation.
-- name: ListForPerson :many
SELECT * FROM memories
WHERE scope = 'household' OR (scope = 'person' AND person_id = ?)
ORDER BY scope, id;

-- name: ListPerson :many
SELECT * FROM memories WHERE scope = 'person' AND person_id = ? ORDER BY id;

-- name: ListHousehold :many
SELECT * FROM memories WHERE scope = 'household' ORDER BY id;

-- Person memories saved in one conversation (a group's reference list).
-- name: ListPersonInConversation :many
SELECT * FROM memories WHERE scope = 'person' AND conversation_id = ? ORDER BY id;

-- name: GetMemory :one
SELECT * FROM memories WHERE id = ?;

-- name: UpdateMemory :execrows
UPDATE memories SET body = ?, source = ?, updated_at = ? WHERE id = ?;

-- name: DeleteMemory :execrows
DELETE FROM memories WHERE id = ?;

-- name: CountPerson :one
SELECT COUNT(*) FROM memories WHERE scope = 'person' AND person_id = ?;

-- name: CountHousehold :one
SELECT COUNT(*) FROM memories WHERE scope = 'household';

-- name: GetCursor :one
SELECT last_message_id FROM memory_cursors WHERE transport = ? AND conversation_id = ?;

-- name: SetCursor :exec
INSERT INTO memory_cursors (transport, conversation_id, last_message_id, updated_at) VALUES (?, ?, ?, ?)
ON CONFLICT (transport, conversation_id) DO UPDATE
SET last_message_id = excluded.last_message_id, updated_at = excluded.updated_at;
