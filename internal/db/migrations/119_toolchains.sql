-- Toolchains: compound tools the model authors on request ("make a toolchain for X") and the
-- engine then injects into the agent loop as first-class tools. A chain is a saved script over
-- the existing tools (agent/script.go is the runtime); skills are distilled prose, chains are
-- distilled executable procedure. No new powers are granted: every inner tool call keeps its
-- own mounting, confirmation and taint gates, which is why chains need no approval step.
CREATE TABLE toolchains (
  name        TEXT PRIMARY KEY,
  description TEXT NOT NULL,
  params      JSONB NOT NULL DEFAULT '[]',
  code        TEXT NOT NULL,
  timeout_s   INT  NOT NULL DEFAULT 120,
  created_by  TEXT NOT NULL DEFAULT '',
  created_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
