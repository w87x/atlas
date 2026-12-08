-- One-shot schedules: a job created with an at time fires once and finishes itself. Before this,
-- every once-shaped ask ("remind me at 17:00", "check the result tomorrow at 9") could only be
-- expressed as a recurring cron — which re-fires daily or yearly until something finishes it.
ALTER TABLE crons ADD COLUMN IF NOT EXISTS once boolean NOT NULL DEFAULT false;
