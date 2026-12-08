-- sync_state ------------------------------------------------

-- name: GetSyncState :one
SELECT value FROM sync_state WHERE key = ?;

-- name: SetSyncState :exec
INSERT INTO sync_state (key, value, updated_at) VALUES (?, ?, ?)
ON CONFLICT (key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at;

-- persons ------------------------------------------------

-- name: ListPersons :many
SELECT * FROM persons ORDER BY id;

-- name: GetPersonByName :one
SELECT * FROM persons WHERE name = ? COLLATE NOCASE;

-- name: GetPersonByChatID :one
SELECT * FROM persons WHERE chat_id = ?;

-- name: InsertPerson :one
INSERT INTO persons (name, role, birthdate, chat_id, norish_user_id, notes_text, allergies_json,
                     diet_override, source, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING *;

-- name: UpdatePersonFromConfig :exec
UPDATE persons
SET role = ?, birthdate = ?, chat_id = ?, norish_user_id = ?, notes_text = ?, allergies_json = ?,
    diet_override = ?, updated_at = ?
WHERE id = ?;

-- household_settings ------------------------------------------------

-- name: GetSetting :one
SELECT * FROM household_settings WHERE key = ?;

-- name: InsertSettingIfMissing :exec
INSERT INTO household_settings (key, value_json, updated_by, updated_at) VALUES (?, ?, ?, ?)
ON CONFLICT (key) DO NOTHING;

-- name: SetSetting :exec
INSERT INTO household_settings (key, value_json, updated_by, updated_at) VALUES (?, ?, ?, ?)
ON CONFLICT (key) DO UPDATE SET value_json = excluded.value_json, updated_by = excluded.updated_by,
  updated_at = excluded.updated_at;

-- messages ------------------------------------------------

-- name: InsertMessage :one
INSERT INTO messages (transport, conversation_id, author_id, sent_ts, direction, person_id, author_name,
  kind, body, reply_to_author, reply_to_ts, reaction_emoji, reaction_target_author, reaction_target_ts,
  reaction_removed, attachments_json, mentions_bot, profile, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (transport, conversation_id, author_id, sent_ts) DO NOTHING
RETURNING id;

-- Newest first (by log order, not sender clocks); callers reverse.
-- Incoming messages are bounded by max_id; the bot's own messages are
-- always included.
-- name: RecentMessages :many
SELECT * FROM messages
WHERE transport = sqlc.arg(transport) AND conversation_id = sqlc.arg(conversation_id)
  AND (id <= sqlc.arg(max_id) OR direction = 'out')
ORDER BY id DESC
LIMIT sqlc.arg(limit);

-- Each logged conversation with its newest message id, and the profile
-- that message was logged under (SQLite takes bare columns from the MAX row).
-- name: LoggedConversations :many
SELECT transport, conversation_id, CAST(MAX(id) AS INTEGER) AS max_id, profile
FROM messages
GROUP BY transport, conversation_id
ORDER BY transport, conversation_id;

-- name: MessagesAfter :many
SELECT * FROM messages
WHERE transport = ? AND conversation_id = ? AND id > ?
ORDER BY id
LIMIT ?;

-- name: SetMessageAttachments :exec
UPDATE messages SET attachments_json = ? WHERE id = ?;

-- name: GetMessageByRef :one
SELECT * FROM messages
WHERE transport = ? AND conversation_id = ? AND author_id = ? AND sent_ts = ?;

-- agent_runs ------------------------------------------------

-- name: InsertAgentRun :one
INSERT INTO agent_runs (kind, profile, conversation_id, trigger, model, input_summary, transcript_json,
  tokens_in, tokens_out, duration_ms, outcome, error, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING id;

-- Whether a chat run has answered a message (trigger is "<author>@<ts>").
-- name: ChatRunAnswered :one
SELECT EXISTS (
  SELECT 1 FROM agent_runs
  WHERE kind = 'chat' AND conversation_id = ? AND trigger = ? AND outcome = 'ok'
) AS answered;

-- Whether a person has written in a conversation (proof that a module may
-- notify them there).
-- name: PersonSpokeIn :one
SELECT EXISTS (
  SELECT 1 FROM messages
  WHERE transport = ? AND conversation_id = ? AND person_id = ? AND direction = 'in'
) AS spoke;

-- notices ------------------------------------------------

-- name: InsertNotice :one
INSERT INTO notices (transport, conversation_id, sent_ts, module, person_id, created_at)
VALUES (?, ?, ?, ?, ?, ?)
RETURNING id;

-- name: GetNoticeByRef :one
SELECT * FROM notices WHERE transport = ? AND conversation_id = ? AND sent_ts = ?;

-- A person's notices sent at a timestamp (read receipts carry only that).
-- name: NoticesBySentTS :many
SELECT * FROM notices WHERE transport = ? AND sent_ts = ? AND person_id = ?;

-- What the bot sent as some of a module's notices to one person in one
-- conversation, oldest first. Ids from anywhere else match nothing.
-- name: NoticeMessages :many
SELECT n.id, m.body, m.created_at FROM notices n
JOIN messages m ON m.transport = n.transport AND m.conversation_id = n.conversation_id
  AND m.sent_ts = n.sent_ts AND m.direction = 'out'
WHERE n.transport = sqlc.arg(transport) AND n.conversation_id = sqlc.arg(conversation_id)
  AND n.module = sqlc.arg(module) AND n.person_id = sqlc.arg(person_id)
  AND n.id IN (sqlc.slice(ids))
ORDER BY n.id;
