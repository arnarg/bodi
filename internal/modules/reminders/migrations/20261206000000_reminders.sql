-- +goose Up

-- Reminders a person set. They belong to the person and fire in the
-- conversation they were set from (module.Notifier checks that the
-- conversation is bound to a profile using reminders and that the person
-- writes there).
CREATE TABLE reminders (
  id INTEGER PRIMARY KEY,
  person_id INTEGER NOT NULL REFERENCES persons(id) ON DELETE CASCADE,
  conversation_id TEXT NOT NULL,               -- group:<id> | direct:<peer>
  profile TEXT NOT NULL DEFAULT '',            -- profile it was set from (provenance)
  body TEXT NOT NULL,
  due_at TEXT NOT NULL,                        -- next firing, RFC3339 UTC
  anchor_at TEXT NOT NULL,                     -- first occurrence; repeats count from here
  repeat_json TEXT NOT NULL DEFAULT '',        -- '' = once, else a Repeat rule
  status TEXT NOT NULL DEFAULT 'pending',      -- pending | done | cancelled | failed
  fired_count INTEGER NOT NULL DEFAULT 0,
  last_fired_at TEXT,
  error TEXT NOT NULL DEFAULT '',
  created_at TEXT NOT NULL,
  updated_at TEXT NOT NULL
);
CREATE INDEX idx_reminders_due ON reminders(status, due_at);
CREATE INDEX idx_reminders_person ON reminders(person_id, status, due_at);

-- +goose Down
DROP TABLE reminders;
