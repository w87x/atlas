-- Secret cards: named credentials the user keeps in Settings and the agent references without
-- ever seeing the value. The model is told a card exists (name, description) and may ask for it
-- by name in specific tool fields (browser_type text); the value is resolved at execution time
-- inside the tool and scrubbed from every result the tool returns. This is the boundary that
-- keeps a login out of chat text, tool previews and memory: until now a credential the
-- integrations did not cover could only reach a tool by being typed into the conversation.
-- The value sits in the database in the clear, exactly like the integration credentials in
-- settings (same trust boundary: the machine the user already trusts with their Synology
-- password); what changes is that the model context never holds it.
CREATE TABLE secrets (
  name        TEXT PRIMARY KEY,
  description TEXT NOT NULL DEFAULT '',
  secret      TEXT NOT NULL,
  created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
  updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
