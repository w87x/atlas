-- The scheduler, slim single-agent port of PRISM's autonomy: crons (each firing starts a fresh session of
-- the agent with a standing prompt) and their edit history, recreated after migration 100 removed the
-- multi-agent machinery. The Heartbeat checklist is one system cron under the hood (see internal/scheduler).
CREATE TABLE IF NOT EXISTS crons (
  id       bigserial PRIMARY KEY,
  name     text NOT NULL,
  agent    text NOT NULL,
  expr     text NOT NULL,
  prompt   text NOT NULL,
  enabled  boolean NOT NULL DEFAULT true,
  system   boolean NOT NULL DEFAULT false,
  last_run timestamptz,
  next_run timestamptz,
  finished_at   timestamptz,
  finished_note text NOT NULL DEFAULT ''
);

-- cron_history: what a scheduled job looked like before each change, so any change can be undone.
CREATE TABLE IF NOT EXISTS cron_history (
  id      bigserial PRIMARY KEY,
  cron_id bigint NOT NULL,
  name    text NOT NULL,
  agent   text NOT NULL,
  expr    text NOT NULL,
  prompt  text NOT NULL,
  enabled boolean NOT NULL,
  reason  text NOT NULL DEFAULT '',
  at      timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS cron_history_idx ON cron_history (cron_id, id DESC);
