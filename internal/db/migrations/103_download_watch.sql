-- Download watcher: a snapshot of Download Station's task list between polls, so the watcher can
-- tell a downloading→finished transition from a task that was already complete when it first
-- looked (those are recorded as settled, never re-notified). done marks completions already
-- handled — the flag, not the status, is what makes notifications fire exactly once across
-- restarts. moved/move_task_id track the copy-then-delete file move: moves are made as a plain
-- copy first and the original is deleted only once the copy is confirmed, so an in-flight copy is
-- resumed-checkable by task id on the next tick instead of being started twice.
--
-- The move rules themselves (pattern → destination) live with the rest of the watcher config in
-- the "download_watch" settings key — the settings store is already editable from the UI's
-- Integrations panel, which keeps rules a single source of truth with no extra RPC.
CREATE TABLE download_watch_tasks (
  task_id      text PRIMARY KEY,             -- Download Station task id (dbid_…)
  title        text NOT NULL DEFAULT '',
  status       text NOT NULL DEFAULT '',     -- last status seen (downloading, finished, seeding, …)
  size         bigint NOT NULL DEFAULT 0,
  done         boolean NOT NULL DEFAULT false, -- the completion was handled: notified, move settled
  moved        boolean NOT NULL DEFAULT true,  -- false = a rule-matched move is still pending
  move_task_id text NOT NULL DEFAULT '',      -- CopyMove task of an in-flight copy (copy half of a move)
  updated_at  timestamptz NOT NULL DEFAULT now()
);
