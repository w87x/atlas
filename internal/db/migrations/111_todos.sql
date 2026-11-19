-- Todos: the agent's durable step list. A todo is one step of work the agent writes down so a job
-- interrupted by a restart can be picked back up instead of quietly forgotten. The table is
-- deliberately bare — no events, no audit trail: the list exists for continuation ("what was I
-- doing?"), not history ("what did I do?"), so a finished step keeps nothing but its done_at and a
-- removed step is a hard delete. No triggers either — the service layer maintains updated_at in
-- its own UPDATE statements. IF NOT EXISTS keeps the migration idempotent, like the rest of the
-- 1xx series.
CREATE TABLE IF NOT EXISTS todos (
  id         bigserial PRIMARY KEY,
  text       text        NOT NULL, -- the step; trimmed and clamped to 512 bytes by the service, never empty
  note       text        NOT NULL DEFAULT '', -- optional how/why detail; clamped to 2048 bytes
  done       boolean     NOT NULL DEFAULT false,
  done_at    timestamptz, -- set once by the first Done (the service is idempotent); NULL while open
  created_at timestamptz NOT NULL DEFAULT now(),
  updated_at timestamptz NOT NULL DEFAULT now()
);
