-- +goose Up

-- Long-term memory (docs/modules/memory.md). A person memory is one
-- person's and is shown only in their direct chats and in the conversation
-- it was saved in; a household memory is shown to everyone.
-- AUTOINCREMENT: ids appear in chat history ("forget 12"), so a deleted
-- memory's id is never given to another.
CREATE TABLE memories (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  scope TEXT NOT NULL CHECK (scope IN ('person', 'household')),
  person_id INTEGER REFERENCES persons(id) ON DELETE CASCADE,  -- owner of a person memory; NULL for household
  body TEXT NOT NULL,
  source TEXT NOT NULL CHECK (source IN ('explicit', 'inferred')), -- said with a tool, or worded by the nightly job
  saved_by INTEGER REFERENCES persons(id) ON DELETE SET NULL,     -- who saved it with a tool; NULL when inferred
  conversation_id TEXT NOT NULL DEFAULT '',    -- where it was saved or learned; '' for imported notes
  profile TEXT NOT NULL DEFAULT '',            -- profile it was saved or learned under
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL,
  CHECK ((scope = 'person') = (person_id IS NOT NULL))
);
CREATE INDEX idx_memories_person ON memories(person_id, id);

-- How far memory.consolidate has read each conversation's log.
CREATE TABLE memory_cursors (
  transport TEXT NOT NULL,
  conversation_id TEXT NOT NULL,
  last_message_id INTEGER NOT NULL,
  updated_at TEXT NOT NULL,
  PRIMARY KEY (transport, conversation_id)
);

-- Move the notes module's notes over as explicit person memories, keeping
-- their ids. The notes table exists only where the notes module ran, so
-- create an empty one otherwise; either way it's dropped after the copy.
CREATE TABLE IF NOT EXISTS notes (
  id INTEGER PRIMARY KEY,
  person_id INTEGER NOT NULL REFERENCES persons(id) ON DELETE CASCADE,
  body TEXT NOT NULL,
  profile TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL
);
INSERT INTO memories (id, scope, person_id, body, source, saved_by, conversation_id, profile, created_at, updated_at)
SELECT id, 'person', person_id, body, 'explicit', person_id, '', profile, created_at, created_at
FROM notes ORDER BY id;
DROP TABLE notes;
DROP TABLE IF EXISTS goose_notes;

-- +goose Down
DROP TABLE memory_cursors;
DROP TABLE memories;
