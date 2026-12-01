-- 118_discord_topics: the Discord channel's thread bookkeeping (integrations/discord). Same shape as
-- telegram_topics: one row per public thread an agent opened in the bound notices channel, so a
-- notice with a topic reopens its thread instead of forking a new one.

CREATE TABLE discord_topics (
    id          bigserial PRIMARY KEY,
    channel_id  text NOT NULL,
    thread_id   text NOT NULL,
    name        text NOT NULL,
    purpose     text NOT NULL DEFAULT '',
    created_by  text NOT NULL DEFAULT '',
    created_at  timestamptz NOT NULL DEFAULT now(),
    UNIQUE (channel_id, thread_id),
    UNIQUE (channel_id, name)
);
