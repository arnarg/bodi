-- +goose Up

-- Things a person asked the bot to remember. Scoped to the person, not the
-- profile: whatever profile they talk to sees their notes (if it has the
-- notes tools).
CREATE TABLE notes (
  id INTEGER PRIMARY KEY,
  person_id INTEGER NOT NULL REFERENCES persons(id) ON DELETE CASCADE,
  body TEXT NOT NULL,
  profile TEXT NOT NULL DEFAULT '',            -- profile it was saved from (provenance)
  created_at TEXT NOT NULL
);
CREATE INDEX idx_notes_person ON notes(person_id, id);

-- +goose Down
DROP TABLE notes;
