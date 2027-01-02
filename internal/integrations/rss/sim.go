package rss

import (
	"crypto/sha1"
	"fmt"
	"net/url"
	"time"
)

// The sim lane: a simulated atlas still refreshes feeds — the items come
// from these fixtures instead. GUIDs derive from the feed URL and title, so
// the second refresh dedupes exactly the way a real unchanged feed would,
// and the read state, the summaries and the whats_new report all run for real.

var simArticleTitles = []string{
	"Simulated Feed: The First Article",
	"Notes from the Sim Lane",
	"A Fixture, Mostly",
	"Reading the Simulated Papers",
}

func (s *Service) simFetch(feedURL string) *parsedFeed {
	now := time.Now()
	host := feedHost(feedURL)
	items := make([]parsedItem, 0, len(simArticleTitles))
	for i, title := range simArticleTitles {
		guid := fmt.Sprintf("%x", sha1.Sum([]byte(feedURL+"#"+title)))[:16]
		t := now.Add(-time.Duration(i) * 6 * time.Hour)
		items = append(items, parsedItem{
			GUID:      guid,
			Title:     title + " — " + host,
			URL:       "https://sim.local/articles/" + guid,
			Published: &t,
			Summary:   "A simulated article: the feed answers from fixtures.",
		})
	}
	return &parsedFeed{Title: "Simulated Feed — " + host, Items: items}
}

func feedHost(feedURL string) string {
	if u, err := url.Parse(feedURL); err == nil && u.Host != "" {
		return u.Host
	}
	return feedURL
}
