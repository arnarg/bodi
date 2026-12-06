-- +goose Up

-- Messages a module sent through module.Notifier on behalf of one person.
-- Reactions to them are routed back to that module
-- (module.ReactionHandler), and only when the person reacting is the one
-- the notice was for.
CREATE TABLE notices (
  id INTEGER PRIMARY KEY,
  transport TEXT NOT NULL,
  conversation_id TEXT NOT NULL,
  sent_ts INTEGER NOT NULL,                    -- the message's transport timestamp
  module TEXT NOT NULL,
  person_id INTEGER NOT NULL REFERENCES persons(id) ON DELETE CASCADE,
  created_at TEXT NOT NULL,
  UNIQUE (transport, conversation_id, sent_ts)
);

-- +goose Down
DROP TABLE notices;
