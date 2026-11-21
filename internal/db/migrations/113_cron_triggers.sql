-- Event-driven crons: the same standing job gains an optional trigger so it can fire on what a tracker
-- observed — a row added or changed, a missing row back, an alert crossing — instead of only on its
-- expression. Reacting to the event beats re-polling on a timer for anything a tracker already watches,
-- and the filter needs somewhere durable to live. jsonb (the scheduler's Trigger shape: tracker, kinds,
-- key, column, contains); absent = the time-driven cron of before, untouched.
ALTER TABLE crons ADD COLUMN IF NOT EXISTS trigger jsonb;
