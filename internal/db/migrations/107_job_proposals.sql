-- Job hygiene and reply-to-act briefings, the single-agent port of PRISM's autonomy machinery:
--  job_proposals    what the job review (internal/scheduler/jobs.go) proposes: merging near-duplicate
--                   scheduled jobs into one, rewriting a job that keeps failing. A proposal waits for the
--                   user in Autonomy → Schedules unless the autonomy dial (Autonomy.JobsMode) lets small
--                   or all changes apply by themselves; what applying changed is kept in cron_history
--                   (migration 101), so every proposal can be undone.
--  briefings.parent_cron_id  links a briefing to the schedule whose run produced it. Replying to such a
--                   briefing is an instruction: "go" dispatches a fresh user task built from the
--                   schedule's standing prompt plus the reply (internal/app/briefings.go).
ALTER TABLE briefings ADD COLUMN IF NOT EXISTS parent_cron_id bigint;

CREATE TABLE IF NOT EXISTS job_proposals (
  id         bigserial PRIMARY KEY,
  kind       text NOT NULL CHECK (kind IN ('merge','rewrite')),
  cron_ids   bigint[] NOT NULL,
  title      text NOT NULL DEFAULT '',
  new_prompt text NOT NULL,
  new_expr   text NOT NULL DEFAULT '',
  rationale  text NOT NULL DEFAULT '',
  evidence   text NOT NULL DEFAULT '',
  status     text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','applied','dismissed','undone')),
  auto       boolean NOT NULL DEFAULT false,
  undo_ids   bigint[] NOT NULL DEFAULT '{}',            -- cron_history rows that restore what applying it changed
  created_at timestamptz NOT NULL DEFAULT now(),
  decided_at timestamptz
);
CREATE INDEX IF NOT EXISTS job_proposals_pending_idx ON job_proposals (status) WHERE status = 'pending';
