-- +goose Up

-- Key/value bookkeeping: job results, cursors.
CREATE TABLE sync_state (
  key TEXT PRIMARY KEY,
  value TEXT NOT NULL,
  updated_at TEXT NOT NULL
);

-- ─────────────────────────── Household (shared by every profile and module) ───────────────────────────
CREATE TABLE persons (
  id INTEGER PRIMARY KEY,
  name TEXT NOT NULL UNIQUE COLLATE NOCASE,
  role TEXT NOT NULL DEFAULT 'adult',          -- adult | child
  birthdate TEXT,                              -- YYYY-MM-DD
  chat_id TEXT UNIQUE,                         -- transport identity (Signal ACI/number, console name)
  norish_user_id TEXT,
  notes_text TEXT NOT NULL DEFAULT '',
  allergies_json TEXT NOT NULL DEFAULT '[]',   -- allergen families, hard constraint
  diet_override TEXT,                          -- personal diet stricter than the household's, or NULL
  source TEXT NOT NULL DEFAULT 'config',       -- config | chat
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL
);

-- Household-wide settings modules may own (e.g. meals: diet). JSON values.
CREATE TABLE household_settings (
  key TEXT PRIMARY KEY,
  value_json TEXT NOT NULL,
  updated_by TEXT NOT NULL,                    -- config | person:<id> | module:<name>
  updated_at TEXT NOT NULL
);

-- ─────────────────────────── Conversation ───────────────────────────
-- Only conversations bound to a profile are logged.
CREATE TABLE messages (
  id INTEGER PRIMARY KEY,
  transport TEXT NOT NULL,                     -- signal | console
  conversation_id TEXT NOT NULL,               -- group:<id> | direct:<peer>
  author_id TEXT NOT NULL,
  sent_ts INTEGER NOT NULL,                    -- transport timestamp (Signal: ms since epoch)
  direction TEXT NOT NULL,                     -- in | out
  person_id INTEGER REFERENCES persons(id),
  author_name TEXT NOT NULL DEFAULT '',        -- display name at the time (strangers have no person)
  kind TEXT NOT NULL,                          -- text | reaction | attachment
  body TEXT NOT NULL DEFAULT '',
  reply_to_author TEXT,
  reply_to_ts INTEGER,
  reaction_emoji TEXT,
  reaction_target_author TEXT,
  reaction_target_ts INTEGER,
  reaction_removed INTEGER NOT NULL DEFAULT 0,
  attachments_json TEXT NOT NULL DEFAULT '[]',
  mentions_bot INTEGER NOT NULL DEFAULT 0,
  profile TEXT NOT NULL DEFAULT '',            -- profile the conversation was bound to
  created_at TEXT NOT NULL,
  UNIQUE (transport, conversation_id, author_id, sent_ts)
);
CREATE INDEX idx_messages_conversation ON messages(transport, conversation_id, sent_ts);

-- ─────────────────────────── Runs ───────────────────────────
CREATE TABLE agent_runs (
  id INTEGER PRIMARY KEY,
  kind TEXT NOT NULL,                          -- chat | <module>.<job> | classify_ingredients | …
  profile TEXT NOT NULL DEFAULT '',
  conversation_id TEXT NOT NULL DEFAULT '',
  trigger TEXT NOT NULL DEFAULT '',
  model TEXT NOT NULL DEFAULT '',
  input_summary TEXT NOT NULL DEFAULT '',
  transcript_json TEXT NOT NULL DEFAULT '',
  tokens_in INTEGER NOT NULL DEFAULT 0,
  tokens_out INTEGER NOT NULL DEFAULT 0,
  duration_ms INTEGER NOT NULL DEFAULT 0,
  outcome TEXT NOT NULL,                       -- ok | error
  error TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL
);

-- +goose Down
DROP TABLE agent_runs;
DROP TABLE messages;
DROP TABLE household_settings;
DROP TABLE persons;
DROP TABLE sync_state;
