package jackett

import (
	"context"
	"crypto/sha1"
	"fmt"
	"net/url"
	"sort"
	"time"

	"atlas/internal/settings"
)

// The sim lane: a simulated atlas still searches for torrents — results come
// from these fixtures instead of a Jackett instance, so the whole flow
// (search → stage → download) runs without a tracker network behind it. The
// magnets are well-formed and deterministic (the info hash is derived from the
// query), and staging is the real thing: the link store is local.

// simDiscover is what discover() answers in the sim lane.
func (s *Service) simDiscover(ctx context.Context, cfg settings.Jackett) ([]struct{ ID, Name string }, error) {
	return []struct{ ID, Name string }{
		{"sim-public", "Simulated Public"},
		{"sim-hd", "SimTrackers HD"},
	}, nil
}

// simSearch is the fixture table for search(): a handful of plausible results
// that echo the query back, so a staged link names what was searched for. The
// min_seeders filter and the limit are applied the way the real search does,
// so the tool's output is indistinguishable in shape.
func (s *Service) simSearch(p searchParams) []apiResult {
	q := p.query
	if q == "" {
		q = "untitled"
	}
	tracker := "SimTrackers"
	if p.indexer != "" && p.indexer != "all" {
		tracker = "Sim:" + p.indexer
	}
	mk := func(i int, title, cat string, size int64, seeders int) apiResult {
		hash := fmt.Sprintf("%x", sha1.Sum([]byte(fmt.Sprintf("%s#%d", q, i))))
		return apiResult{
			Title:        title,
			Tracker:      tracker,
			CategoryDesc: cat,
			Size:         size,
			Seeders:      seeders,
			PublishDate:  time.Now().Add(-time.Duration(i) * 36 * time.Hour).UTC().Format(time.RFC3339),
			MagnetUri:    fmt.Sprintf("magnet:?xt=urn:btih:%s&dn=%s", hash, url.QueryEscape(title)),
		}
	}
	results := []apiResult{
		mk(0, q+" (2024) [1080p WEB-DL x264]", "HD - Movies", 8_900_000_000, 342),
		mk(1, q+" (2024) [2160p HDR]", "Ultra HD - Movies", 24_600_000_000, 187),
		mk(2, q+" S01-S03 Complete [1080p]", "TV - HD", 45_100_000_000, 96),
		mk(3, q+" (Remux) [1080p AVC]", "HD - Movies", 45_100_000_000, 41),
		mk(4, q+" [XviD, dual audio]", "Movies - XviD", 1_400_000_000, 12),
	}
	var out []apiResult
	for _, r := range results {
		if p.minSeeders > 0 && r.Seeders < p.minSeeders {
			continue
		}
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Seeders > out[j].Seeders })
	if p.limit > 0 && len(out) > p.limit {
		out = out[:p.limit]
	}
	return out
}
