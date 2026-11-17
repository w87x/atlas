-- Page watch: URLs the assistant polls for changes on a plain schedule — the classic "tell me when
-- this comes back in stock / when the price drops". Each row is one watched page: an optional regex
-- whose first capture is the observed value (the whole tag-stripped page when empty), a poll
-- interval in minutes, and the last observed snapshot. Detection is deterministic — the poller
-- hashes what it extracts and compares hashes, no model in the loop — and reports land as one-line
-- text diffs, which read reliably.
--
-- last_hash doubles as the state machine: '' means no baseline (never checked, or the extract
-- changed and the stored snapshot is void), so the next check records a baseline and never alerts.
-- A fetch failure, a page too short to be real content (redirect stubs, SPA shells) or a regex
-- miss is stored as an "error: …" value, and only value→value changes alert — a flapping page
-- cannot spam notifications. Next-due is computed as COALESCE(last_checked,
-- created_at) plus the interval, cast to a UTC wall clock first — timestamptz +
-- interval is only stable (it depends on the session's TimeZone), so the index
-- expresses the same thing in immutable form: AT TIME ZONE 'UTC', then
-- make_interval (int * interval is not a Postgres operator). Rescheduling a
-- watch is just "write last_checked"; the partial expression index keeps the
-- due-scan on the enabled rows cheap.
CREATE TABLE page_watch (
  id               bigserial PRIMARY KEY,
  url              text NOT NULL UNIQUE,
  label            text NOT NULL DEFAULT '', -- optional name the watch is shown under
  extract          text NOT NULL DEFAULT '',  -- regex over the page's plain text; '' = whole page
  interval_minutes int NOT NULL DEFAULT 30,   -- poll interval; floor 5 is applied by the package
  enabled          boolean NOT NULL DEFAULT true,
  last_hash        text NOT NULL DEFAULT '',  -- fingerprint of the last observation ('' = no baseline)
  last_value       text NOT NULL DEFAULT '',  -- last observed value, or an "error: …" state
  last_checked     timestamptz,
  created_at       timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS page_watch_due_idx
  ON page_watch ((COALESCE(last_checked, created_at) AT TIME ZONE 'UTC' + make_interval(mins => interval_minutes)))
  WHERE enabled;
