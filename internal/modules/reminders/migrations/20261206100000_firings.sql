-- +goose Up

-- follow_up: if a firing isn't acknowledged, send one follow-up later.
ALTER TABLE reminders ADD COLUMN follow_up INTEGER NOT NULL DEFAULT 0;

-- One row per time a reminder was sent. Snoozes and the follow-up belong
-- to the firing, so snoozing a repeating reminder doesn't move its
-- schedule.
CREATE TABLE firings (
  id INTEGER PRIMARY KEY,
  reminder_id INTEGER NOT NULL REFERENCES reminders(id) ON DELETE CASCADE,
  fired_at TEXT NOT NULL,                      -- RFC3339 UTC
  outcome TEXT NOT NULL DEFAULT 'open',        -- open | done | dismissed
  next_at TEXT,                                -- when to send again (RFC3339 UTC); NULL = nothing scheduled
  next_kind TEXT NOT NULL DEFAULT '',          -- snooze | follow_up
  followed_up INTEGER NOT NULL DEFAULT 0,      -- the one follow-up was sent
  updated_at TEXT NOT NULL
);
CREATE INDEX idx_firings_next ON firings(outcome, next_at);
CREATE INDEX idx_firings_reminder ON firings(reminder_id, id);

-- The messages sent for a firing (the reminder, a snooze confirmation, a
-- snoozed or follow-up message) by core notice id, so a reaction to any
-- of them finds the firing.
CREATE TABLE firing_messages (
  notice_id INTEGER PRIMARY KEY,
  firing_id INTEGER NOT NULL REFERENCES firings(id) ON DELETE CASCADE
);

-- +goose Down
DROP TABLE firing_messages;
DROP TABLE firings;
ALTER TABLE reminders DROP COLUMN follow_up;
