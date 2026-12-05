-- Prompt-cache accounting: llm_calls gains the part of tokens_in the provider served from its
-- prompt cache (OpenAI-style usage.prompt_tokens_details.cached_tokens). The system prompt is
-- resent with the whole history on every iteration of a run, so cache hits are where the money
-- is; recording them turns "is the prefix stable" from a guess into a number on the usage page.
-- 0 everywhere before this migration (and for providers that do not report the field).
ALTER TABLE llm_calls ADD COLUMN tokens_cached BIGINT NOT NULL DEFAULT 0;
