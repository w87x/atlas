-- "What I remembered": the durable facts that actually reached the model this turn — the auto-recall
-- pack's post-budget subset (see agent/prompt.go recall), not its candidates — ride on the agent reply
-- as structured jsonb. The chat renders them as a dimmed, collapsed footer under the message, so memory
-- recall is visible and wrong or creepy recall has a surface to be caught on. jsonb (the same mechanism
-- as tasks.ctx_breakdown and memory_ops.payload) rather than a column per field: display-only data the
-- chat never queries by, so future footer tweaks cost no migration.
ALTER TABLE chat_messages ADD COLUMN IF NOT EXISTS remembered jsonb NOT NULL DEFAULT '[]';
