-- RSS subscriptions: feeds the agent watches and their items with per-item read state, so
-- "what's new?" starts from the moment a feed was added (its existing backlog is inserted
-- as read) and reports each item exactly once. Ported from the MCP toolbox's rss module.
CREATE TABLE rss_feeds (
  id            bigserial PRIMARY KEY,
  url           text NOT NULL UNIQUE,
  title         text NOT NULL DEFAULT '', -- the feed's own <title>, refreshed from each fetch
  name          text NOT NULL DEFAULT '', -- optional label given when the feed was added
  etag          text NOT NULL DEFAULT '', -- If-None-Match validator from the last fetch
  last_modified text NOT NULL DEFAULT '', -- If-Modified-Since validator from the last fetch
  added_at      timestamptz NOT NULL DEFAULT now(),
  last_fetched  timestamptz
);
CREATE TABLE rss_items (
  id         bigserial PRIMARY KEY,
  feed_id    bigint NOT NULL REFERENCES rss_feeds ON DELETE CASCADE,
  guid       text NOT NULL, -- the item's guid/id, else its link, else a content hash (see itemGUID)
  title      text NOT NULL DEFAULT '',
  url        text NOT NULL DEFAULT '',
  published  timestamptz,
  summary    text NOT NULL DEFAULT '',
  read       boolean NOT NULL DEFAULT false,
  fetched_at timestamptz NOT NULL DEFAULT now(),
  UNIQUE (feed_id, guid)
);
-- whats_new reads exactly this set: unread items, newest first.
CREATE INDEX IF NOT EXISTS rss_items_unread_idx ON rss_items(published DESC NULLS LAST, fetched_at DESC) WHERE NOT read;
