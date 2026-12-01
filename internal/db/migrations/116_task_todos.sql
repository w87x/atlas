-- Task-scoped todos: a step written while working a task belongs to that task, so the run that owns
-- it reads back its own steps (and the Tasks page can show them as checkpoints under the task).
-- NULL keeps the step global — the legacy rows and every chat turn's steps, which have no task to
-- belong to. Steps die with their task (ON DELETE CASCADE, the same fold as task_summaries): a
-- pruned task's plan is not worth keeping once the task itself is gone. The partial index serves the
-- per-task lookups; the global reads scan the table exactly as before.
ALTER TABLE todos ADD COLUMN IF NOT EXISTS task_id bigint REFERENCES tasks(id) ON DELETE CASCADE;
CREATE INDEX IF NOT EXISTS todos_task_idx ON todos(task_id) WHERE task_id IS NOT NULL;
