-- Chat search: chat_messages is the one store a palette query cannot ILIKE across — months of
-- conversation make it the biggest text table in the database — so it gets the same generated
-- tsvector + GIN treatment memory facts already have (001). Nothing writes to it: Postgres keeps
-- the column in step, and the search service (internal/search) is the only reader.
ALTER TABLE chat_messages ADD COLUMN tsv tsvector GENERATED ALWAYS AS (to_tsvector('simple', text)) STORED;
CREATE INDEX chat_messages_tsv_idx ON chat_messages USING gin(tsv);
