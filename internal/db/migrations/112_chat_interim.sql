-- Interim chat notes: the assistant's one-line progress between tool calls becomes a real (dimmed)
-- chat message instead of evaporating when the run's live tile ends — the chat keeps the dialog that
-- streamed past during the run, in order, between the user's ask and the final answer.
ALTER TABLE chat_messages ADD COLUMN IF NOT EXISTS interim boolean NOT NULL DEFAULT false;
