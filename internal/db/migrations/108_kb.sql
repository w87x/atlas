-- Knowledge base, revived for the single-agent assistant: pages the model distils from the user's memory
-- banks ("a controlled query"), kept current by the regeneration pass (kb.RefreshDue). These tables are
-- prism's migration 004 verbatim (migration 100 dropped them); minus the enrich pass and its agent column,
-- which assumed a team of agents researching gaps. Memory stays the single source of truth: a page records
-- the facts it was built from (sources) and is never served as current once one of them moved.
CREATE TABLE kb_folders (
  id         bigserial PRIMARY KEY,
  parent_id  bigint REFERENCES kb_folders ON DELETE CASCADE,
  name       text NOT NULL,
  query      text NOT NULL DEFAULT '',        -- smart folders describe what belongs inside
  smart      boolean NOT NULL DEFAULT false,
  max_pages  int NOT NULL DEFAULT 6,
  expanded_at timestamptz,
  created_at timestamptz NOT NULL DEFAULT now()
);
CREATE TABLE kb_pages (
  id           bigserial PRIMARY KEY,
  folder_id    bigint REFERENCES kb_folders ON DELETE SET NULL,
  title        text NOT NULL,
  query        text NOT NULL,
  body         text NOT NULL DEFAULT '',
  auto         boolean NOT NULL DEFAULT true,   -- rebuild automatically when memory changed
  status       text NOT NULL DEFAULT 'empty',     -- empty | generating | ready | error
  error        text NOT NULL DEFAULT '',
  sources      bigint[] NOT NULL DEFAULT '{}',   -- memory fact ids the page was built from
  generated_at timestamptz,
  created_at   timestamptz NOT NULL DEFAULT now(),
  updated_at   timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX kb_pages_folder_idx ON kb_pages(folder_id);
