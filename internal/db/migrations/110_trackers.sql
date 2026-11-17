-- Trackers, the memo design revived for the atlas port (docs/memory-model.md): named tables of typed
-- rows that agents refresh by submitting snapshots. One snapshot is one atomic, idempotent run — a
-- complete snapshot marks rows it did not see *missing* ("not observed", never "ceased to exist":
-- rows are never deleted), a partial one leaves absent rows alone. Each run's diff becomes row
-- events, and alerts are deterministic three-valued conditions on the typed columns that fire only
-- on a real transition and never treat an unobserved value as false (state unknown | false | true).
-- The memo-era tables (migration 023) were dropped in migration 100; this is the shape the service
-- layer wants. "values" and "column" are quoted because they are SQL-reserved words worth keeping
-- for the sake of matching the API they store.
CREATE TABLE trackers (
  id          bigserial PRIMARY KEY,
  name        text UNIQUE NOT NULL,
  description text NOT NULL DEFAULT '',
  key_col     text NOT NULL,
  columns     jsonb NOT NULL DEFAULT '[]', -- [{"name":"price","type":"number"}]; includes the key column
  created_at  timestamptz NOT NULL DEFAULT now(),
  updated_at  timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE tracker_rows (
  id            bigserial PRIMARY KEY,
  tracker_id    bigint NOT NULL REFERENCES trackers ON DELETE CASCADE,
  key           text NOT NULL,
  "values"      jsonb NOT NULL DEFAULT '{}', -- coerced values of the non-key columns; an absent column is unobserved
  missing       boolean NOT NULL DEFAULT false, -- set by a complete snapshot that did not see the row
  missing_since timestamptz,
  first_seen    timestamptz NOT NULL DEFAULT now(),
  last_seen     timestamptz NOT NULL DEFAULT now(),
  updated_at    timestamptz NOT NULL DEFAULT now(),
  UNIQUE (tracker_id, key)
);

CREATE TABLE tracker_events (
  id         bigserial PRIMARY KEY,
  tracker_id bigint NOT NULL REFERENCES trackers ON DELETE CASCADE,
  kind       text NOT NULL, -- added | changed | missing | back | alert
  key        text NOT NULL DEFAULT '', -- the row the event is about; for alerts, the row that satisfied
  detail     text NOT NULL DEFAULT '', -- one human line, e.g. "price: 599 → 649"
  data       jsonb NOT NULL DEFAULT '{}', -- {"col":{"from":..,"to":..}} / {"value":..,"target":..}
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX tracker_events_tracker_idx ON tracker_events (tracker_id, id DESC);

CREATE TABLE tracker_alerts (
  id            bigserial PRIMARY KEY,
  tracker_id    bigint NOT NULL REFERENCES trackers ON DELETE CASCADE,
  name          text NOT NULL,
  key           text NOT NULL DEFAULT '', -- empty = evaluated across all live rows
  "column"      text NOT NULL,
  op            text NOT NULL, -- number: eq ne lt le gt ge · text: eq ne contains · bool: eq
  value         text NOT NULL, -- text-encoded comparison value, coerced at evaluation
  state         text NOT NULL DEFAULT 'unknown', -- unknown | false | true; unobserved is never false
  fired_count   int NOT NULL DEFAULT 0,
  last_fired_at timestamptz,
  created_at    timestamptz NOT NULL DEFAULT now(),
  UNIQUE (tracker_id, key, "column", op, value) -- one alert per condition, whatever it is named
);
CREATE INDEX tracker_alerts_tracker_idx ON tracker_alerts (tracker_id);
