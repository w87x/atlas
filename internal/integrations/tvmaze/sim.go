package tvmaze

import (
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// The sim lane: a simulated atlas still tracks shows — the API answers come
// from these fixtures. A search echoes the query back; a show fetch carries a
// next episode; the episode list airdates a few days out, so the schedule
// tool's date window has something to group.

func (s *Service) simGet(path string, out any) error {
	var v any
	switch {
	case strings.HasPrefix(path, "/search/shows"):
		q := ""
		if i := strings.Index(path, "q="); i >= 0 {
			q, _ = url.QueryUnescape(path[i+2:])
		}
		if strings.TrimSpace(q) == "" {
			q = "something"
		}
		v = []searchResult{{Score: 100, Show: *simShow(12345, q)}}
	case strings.Contains(path, "/episodes"):
		v = simEpisodes()
	default: // /shows/{id}, with or without the nextepisode embed
		sh := simShow(simShowID(path), "Simulated Show")
		if strings.Contains(path, "embed=nextepisode") {
			eps := simEpisodes()
			sh.Embedded.NextEpisode = &eps[0]
		}
		v = sh
	}
	// The fixture is marshalled and unmarshalled exactly the way the real
	// response body would be, so out lands in the shape the tools expect.
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return json.Unmarshal(raw, out)
}

// simShow is one fixture show: the same record the search and the by-id fetch
// answer with, so a tracked show resolves consistently.
func simShow(id int, name string) *tvShow {
	return &tvShow{
		ID:        id,
		Name:      name,
		Status:    "Running",
		Premiered: "2019-03-04",
		Summary:   "<p>A simulated show — every field here is a fixture.</p>",
		Network: &struct {
			Name string `json:"name"`
		}{Name: "SimNet"},
	}
}

// simEpisodes are the fixture episodes, airdated relative to today so the
// schedule window has something to find.
func simEpisodes() []tvEpisode {
	today := time.Now().Truncate(24 * time.Hour)
	day := func(d int) string { return today.AddDate(0, 0, d).Format("2006-01-02") }
	nums := []int{4, 5, 6}
	return []tvEpisode{
		{ID: 90001, Name: "The Sim Has Begun", Season: 3, Number: &nums[0], Airdate: day(1), Summary: "<p>Next episode fixture.</p>"},
		{ID: 90002, Name: "Fixture Layers", Season: 3, Number: &nums[1], Airdate: day(3)},
		{ID: 90003, Name: "Airing Soon, Eventually", Season: 3, Number: &nums[2], Airdate: day(8)},
	}
}

// simShowID pulls the show id out of a /shows/{id} path.
func simShowID(path string) int {
	rest := strings.TrimPrefix(path, "/shows/")
	if i := strings.IndexAny(rest, "/?"); i >= 0 {
		rest = rest[:i]
	}
	id, err := strconv.Atoi(rest)
	if err != nil || id <= 0 {
		return 12345
	}
	return id
}
