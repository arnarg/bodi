-- +goose Up

-- Standing instructions for one conversation, added from chat
-- (docs/modules/rules.md). A rule is pending until its author confirms it
-- with a 👍 on the confirmation notice. AUTOINCREMENT: ids appear in chat
-- ("remove rule 3"), so a removed rule's id is never reused.
CREATE TABLE rules (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  transport TEXT NOT NULL,
  conversation_id TEXT NOT NULL,
  profile TEXT NOT NULL DEFAULT '',      -- profile it was added under (informational)
  body TEXT NOT NULL,
  match_json TEXT,                       -- normalized rulematch.Spec; NULL: prompt only
  from_person INTEGER REFERENCES persons(id) ON DELETE CASCADE, -- whose messages it matches; NULL: anyone
  per_hour INTEGER,                      -- its own limit; NULL: modules.rules.per_hour
  added_by INTEGER NOT NULL REFERENCES persons(id) ON DELETE CASCADE,
  status TEXT NOT NULL CHECK (status IN ('pending', 'active')),
  notice_id INTEGER,                     -- the confirmation notice, while pending
  created_at TEXT NOT NULL,
  confirmed_at TEXT,
  fired_count INTEGER NOT NULL DEFAULT 0,
  last_fired_at TEXT
);
CREATE INDEX idx_rules_conversation ON rules(transport, conversation_id, id);
CREATE INDEX idx_rules_notice ON rules(notice_id);

-- +goose Down
DROP TABLE rules;
