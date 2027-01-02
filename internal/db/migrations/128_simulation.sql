-- The sim lane's bookkeeping: meta is the small table a database keeps facts
-- about itself in. runtime_mode classifies which world the database belongs to
-- (normal | simulation), written once by simulation.EnsureMode at first boot —
-- a simulated instance must not pick up the live database (its runs would land
-- in the real chat history) and the live one must not pick up a simulated one.
CREATE TABLE IF NOT EXISTS meta (
    key   text PRIMARY KEY,
    value text NOT NULL
);