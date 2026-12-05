-- Global entity identity: entities were keyed by (bank, name), so the same real-world thing
-- extracted in two banks became two entities with no relation between them — the graph was as
-- siloed as the banks. ident points a member row at its canonical row (the group's
-- representative, most mentions); the canonical itself stays NULL ("stands alone or is one").
-- Rows are not merged across banks: per-bank graphs stay intact for the bank-scoped views, and
-- every identity-aware query groups by COALESCE(ident, id).
ALTER TABLE memory_entities ADD COLUMN ident bigint;

-- partial index: only members are ever looked up by their group
CREATE INDEX memory_entities_ident_idx ON memory_entities(ident) WHERE ident IS NOT NULL;
