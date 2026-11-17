-- Migration 100 dropped tables a few kept single-agent features still use.
-- Restored here: git workspaces and their review/verify columns (kept: workspace_*
-- tools, the auto-review loop, rpc verify), per-repo check commands, task rating
-- meta (kept: task cleanup and the person view's recent-ratings), folder document
-- indexing (kept: ingest), and the single-agent profile row.

CREATE TABLE code_workspaces (
  id         bigserial PRIMARY KEY,
  repo       text NOT NULL,
  path       text NOT NULL,
  branch     text NOT NULL,
  base       text NOT NULL,          -- commit the worktree started from
  agent      text NOT NULL DEFAULT '',
  task_id    bigint,
  status     text NOT NULL DEFAULT 'open',   -- open | kept | applied | discarded
  created_at timestamptz NOT NULL DEFAULT now()
);
ALTER TABLE code_workspaces ADD COLUMN verify_status text NOT NULL DEFAULT '';   -- '' | pass | fail | none
ALTER TABLE code_workspaces ADD COLUMN verify_output text NOT NULL DEFAULT '';
ALTER TABLE code_workspaces ADD COLUMN verify_hash   text NOT NULL DEFAULT '';   -- state of the workspace when it was verified
ALTER TABLE code_workspaces ADD COLUMN verified_at   timestamptz;
ALTER TABLE code_workspaces ADD COLUMN review_task_id bigint;

CREATE TABLE code_projects (
  repo       text PRIMARY KEY,
  build_cmd  text NOT NULL DEFAULT '',
  test_cmd   text NOT NULL DEFAULT '',
  lint_cmd   text NOT NULL DEFAULT '',
  updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE task_meta (
  task_id      bigint PRIMARY KEY,
  criteria     text NOT NULL DEFAULT '',
  criteria_met boolean,
  criteria_gap text NOT NULL DEFAULT '',
  rating       smallint NOT NULL DEFAULT 0,
  rating_note  text NOT NULL DEFAULT '',
  rated_at     timestamptz,
  handover     text NOT NULL DEFAULT '',
  audit        text NOT NULL DEFAULT '',              -- '' (not audited) | ok | problem
  audit_note   text NOT NULL DEFAULT ''
);
CREATE INDEX task_meta_rated_idx ON task_meta (rated_at) WHERE rating <> 0;

CREATE TABLE doc_sources (
  id      bigserial PRIMARY KEY,
  name    text UNIQUE NOT NULL,
  path    text NOT NULL,
  globs   text[] NOT NULL DEFAULT '{*.md,*.txt}',
  indexed_at timestamptz
);
CREATE TABLE doc_chunks (
  id        bigserial PRIMARY KEY,
  source_id bigint NOT NULL REFERENCES doc_sources ON DELETE CASCADE,
  file      text NOT NULL,
  mtime     timestamptz NOT NULL,
  ord       int NOT NULL,
  text      text NOT NULL,
  embedding bytea,
  tsv       tsvector GENERATED ALWAYS AS (to_tsvector('simple', text)) STORED
);
CREATE INDEX doc_chunks_tsv_idx ON doc_chunks USING gin(tsv);

CREATE TABLE agent_profiles (
  id             bigserial PRIMARY KEY,
  name           text UNIQUE NOT NULL,
  grp            text NOT NULL DEFAULT 'General',
  description    text NOT NULL DEFAULT '',
  soul           text NOT NULL DEFAULT '',
  traits         text[] NOT NULL DEFAULT '{}',
  tools          text[] NOT NULL DEFAULT '{}',   -- explicit toolset (beyond the always-on base)
  skills         text[] NOT NULL DEFAULT '{}',
  banks          text[] NOT NULL DEFAULT '{}',   -- extra memory banks readable, "kind:name"
  model          text NOT NULL DEFAULT '',       -- model or list name; empty -> default
  role           text NOT NULL DEFAULT 'worker',
  system         boolean NOT NULL DEFAULT false, -- well-known; cannot be deleted
  can_delegate   boolean NOT NULL DEFAULT false,
  max_iterations int NOT NULL DEFAULT 24,
  enabled        boolean NOT NULL DEFAULT true,
  soul_version   int NOT NULL DEFAULT 1,
  created_at     timestamptz NOT NULL DEFAULT now(),
  updated_at     timestamptz NOT NULL DEFAULT now()
);
INSERT INTO agent_profiles (name, system) VALUES ('Atlas', true) ON CONFLICT (name) DO NOTHING;
