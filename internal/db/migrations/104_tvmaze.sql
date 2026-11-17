-- TVMaze watchlist: the shows the user tracks for air dates. Keyed by TVMaze's own show ID (not the name)
-- so a rename on the site never orphans an entry; name is the display name TVMaze reported when it was added.
CREATE TABLE IF NOT EXISTS tvmaze_watchlist (
  tvmaze_id int         PRIMARY KEY,
  name      text        NOT NULL,
  added_at  timestamptz NOT NULL DEFAULT now()
);
