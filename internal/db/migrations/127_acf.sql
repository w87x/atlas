-- The acf solver's state: cookies, cf_clearance tokens, solve attempts and a
-- small key/value surface. acf ships its own SQLite store; atlas feeds it this
-- one through the acf.Store interface instead, so the clearance cache lives in
-- the main database — migrated, backed up and inspected with everything else,
-- with no second file for the solver to own. The columns mirror acf's SQLite
-- schema (unix seconds for the times) so the store behaves the same wherever
-- the acf library runs.
CREATE TABLE acf_cookies (
  host     TEXT NOT NULL,
  name     TEXT NOT NULL,
  value    TEXT NOT NULL DEFAULT '',
  path     TEXT NOT NULL DEFAULT '/',
  domain   TEXT NOT NULL DEFAULT '',
  expires  BIGINT NOT NULL DEFAULT 0, -- unix seconds; 0 = session cookie
  secure   BOOLEAN NOT NULL DEFAULT false,
  httponly BOOLEAN NOT NULL DEFAULT false,
  updated  BIGINT NOT NULL DEFAULT 0,
  PRIMARY KEY (host, name, path)
);
CREATE TABLE acf_clearance (
  host       TEXT PRIMARY KEY,
  value      TEXT NOT NULL,
  user_agent TEXT NOT NULL DEFAULT '',
  obtained   BIGINT NOT NULL DEFAULT 0,
  expires    BIGINT NOT NULL DEFAULT 0,
  hits       BIGINT NOT NULL DEFAULT 0
);
CREATE TABLE acf_attempts (
  id     BIGINT GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  host   TEXT NOT NULL,
  url    TEXT NOT NULL DEFAULT '',
  at     BIGINT NOT NULL DEFAULT 0,
  engine TEXT NOT NULL DEFAULT '',
  status TEXT NOT NULL DEFAULT '',
  ms     BIGINT NOT NULL DEFAULT 0,
  note   TEXT NOT NULL DEFAULT ''
);
CREATE INDEX acf_attempts_host_idx ON acf_attempts (host);
CREATE TABLE acf_kv (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL DEFAULT ''
);