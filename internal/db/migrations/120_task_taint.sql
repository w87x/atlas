-- Task taint: whether the run behind a task read untrusted content. Set at creation by the
-- spawner when it knows (a tracker event firing a cron, a tainted parent forking a subtask)
-- and at finish from the run result — so a parent reading a tainted child's result taints
-- in turn, and a delegate cannot wash untrusted content clean by handing it to a fresh run.
ALTER TABLE tasks ADD COLUMN IF NOT EXISTS tainted boolean NOT NULL DEFAULT false;
