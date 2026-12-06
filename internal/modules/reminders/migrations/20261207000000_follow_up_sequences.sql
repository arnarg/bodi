-- +goose Up

-- A reminder can have several follow-ups: follow_up_times is how many at
-- most (0 = none, 1 = the default single one), follow_up_after_s the gap
-- before each (0 = the configured follow_up_after).
ALTER TABLE reminders RENAME COLUMN follow_up TO follow_up_times;
ALTER TABLE reminders ADD COLUMN follow_up_after_s INTEGER NOT NULL DEFAULT 0;

-- How many follow-ups of a firing were sent (was 0/1).
ALTER TABLE firings RENAME COLUMN followed_up TO follow_ups_sent;

-- When the person read a message (Signal read receipt), so a follow-up
-- isn't stacked on an unread one.
ALTER TABLE firing_messages ADD COLUMN read_at TEXT;
CREATE INDEX idx_firing_messages_firing ON firing_messages(firing_id, notice_id);

-- +goose Down
DROP INDEX idx_firing_messages_firing;
ALTER TABLE firing_messages DROP COLUMN read_at;
UPDATE firings SET next_kind = '' WHERE next_kind = 'awaiting_read';
UPDATE firings SET follow_ups_sent = MIN(follow_ups_sent, 1);
ALTER TABLE firings RENAME COLUMN follow_ups_sent TO followed_up;
ALTER TABLE reminders DROP COLUMN follow_up_after_s;
UPDATE reminders SET follow_up_times = MIN(follow_up_times, 1);
ALTER TABLE reminders RENAME COLUMN follow_up_times TO follow_up;
