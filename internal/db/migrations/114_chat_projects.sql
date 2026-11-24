-- Chat project visibility is independent of memory-bank status. Hiding a project
-- from chat organization must not archive its memories or affect retrieval.
ALTER TABLE memory_banks ADD COLUMN IF NOT EXISTS chat_hidden boolean NOT NULL DEFAULT false;
