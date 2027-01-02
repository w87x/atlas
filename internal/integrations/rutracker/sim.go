package rutracker

import (
	"fmt"
	"sort"
	"time"
)

// The sim lane: rutracker_search answers from these fixtures — results that
// echo the query — and rutracker_fetch stages a well-formed, content-free
// .torrent built here, so search → fetch → stage runs end to end without the
// tracker (and without the login the tracker would demand).

// simSearchPage is the fixture table for searchPage(): plausible rows that
// echo the query, with the site total kept alongside the way the real page is.
func (s *Service) simSearchPage(q SearchQuery) searchPage {
	mk := func(topicID int64, title, cat string, size int64, seeders, leechers int) Result {
		return Result{
			TopicID:    topicID,
			Title:      title,
			Category:   cat,
			State:      "проверено",
			Size:       size,
			Seeders:    seeders,
			Leechers:   leechers,
			Downloads:  seeders * 7,
			Registered: time.Now().Add(-24 * time.Duration(topicID%97) * time.Hour).Unix(),
		}
	}
	all := []Result{
		mk(42000001, q.Query+" (2024) [1080p WEB-DL]", "Movies", 8_900_000_000, 342, 18),
		mk(42000002, q.Query+" (2024) [2160p HDR]", "Movies", 24_600_000_000, 187, 24),
		mk(42000003, q.Query+" S01-S03 Complete [1080p]", "TV-Series", 45_100_000_000, 96, 11),
		mk(42000004, q.Query+" [XviD, dual audio]", "Movies", 1_400_000_000, 12, 3),
	}
	page := searchPage{Total: len(all), HasTotal: true}
	for _, r := range all {
		if q.MinSeeders > 0 && r.Seeders < q.MinSeeders {
			continue
		}
		page.Results = append(page.Results, r)
	}
	sort.Slice(page.Results, func(i, j int) bool { return page.Results[i].Seeders > page.Results[j].Seeders })
	if q.Limit > 0 && len(page.Results) > q.Limit {
		page.Results = page.Results[:q.Limit]
	}
	return page
}

// simTorrent is a well-formed, content-free .torrent: a real info-hash span,
// an echoing name, a plausible size and tracker — enough for
// fetch → parseTorrent → BuildMagnet → stage to run end to end.
func simTorrent(topicID int64) []byte {
	name := fmt.Sprintf("rutracker-%d-simulated.mkv", topicID)
	announce := "udp://tracker.sim.local:6969/announce"
	return []byte(fmt.Sprintf(
		"d8:announce%d:%s4:infod6:lengthi8900000000e4:name%d:%s12:piece lengthi262144eee",
		len(announce), announce, len(name), name))
}
