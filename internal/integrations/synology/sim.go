package synology

import (
	"encoding/json"
	"net/url"
	"strings"
	"time"
)

// The sim lane: a simulated atlas still talks to a NAS — the DSM WEBAPI
// answers from these fixtures instead. The branch is one call() deep, so
// everything above it runs the real code against fixture responses the way a
// real NAS would send them: the FileStation flows, the tree walk (its
// FileStation lister paging through the fixture folders), the Download
// Station task model and its buckets, and the staged-magnet flow end to end.

// simClientKey is the cached sim client's period key: the sim client is built
// once and never depends on a settings generation.
const simClientKey = "sim"

var simMtime = time.Now().Add(-48 * time.Hour).Unix()

// simDSMCall routes one fixture call: the api+method pair picks the response
// shape. Callers that parse the body (listings, shares, tasks, task ids,
// share links) get the shapes they parse; callers that only check the error
// get a success envelope.
func simDSMCall(c *dsmClient, params url.Values) []byte {
	switch params.Get("api") + "/" + params.Get("method") {
	case "SYNO.FileStation.List/list":
		entries := simListFolder(params.Get("folder_path"))
		return simEnvelope(struct {
			Files []fsFileEntry `json:"files"`
			Total int           `json:"total"`
		}{entries, len(entries)})
	case "SYNO.FileStation.List/list_share":
		return simEnvelope(struct {
			Shares []fsFileEntry `json:"shares"`
		}{simShares()})
	case "SYNO.DownloadStation.Info/getconfig":
		return simEnvelope(struct {
			DefaultDestination string `json:"default_destination"`
		}{"downloads"})
	case "SYNO.DownloadStation.Task/create", "SYNO.DownloadStation2.Task/create":
		return simEnvelope(struct {
			TaskID []string `json:"task_id"`
		}{[]string{"dbid_sim_1"}})
	case "SYNO.DownloadStation.Task/list", "SYNO.DownloadStation2.Task/list":
		tasks := simTasks()
		return simEnvelope(dsTaskList{Total: len(tasks), Tasks: tasks})
	case "SYNO.DownloadStation.Statistic/getinfo":
		return simEnvelope(dsStatistic{SpeedDownload: 12_582_912, SpeedUpload: 524_288})
	case "SYNO.FileStation.Sharing/create":
		return simEnvelope(struct {
			Links []simShareLink `json:"links"`
		}{[]simShareLink{{ID: "sim-share-1", URL: c.base + "/sharing/sim-share-1"}}})
	case "SYNO.FileStation.CopyMove/start":
		// An empty taskid is DSM's synchronous completion: the copy or move
		// is done the moment it is asked for.
		return simEnvelope(struct {
			TaskID string `json:"taskid"`
		}{""})
	case "SYNO.FileStation.CopyMove/status":
		return simEnvelope(struct {
			Finished bool `json:"finished"`
		}{true})
	default: // Rename, Delete, CreateFolder, Pause, Resume, Complete — the error is the answer
		return simEnvelope(struct{}{})
	}
}

// simEnvelope wraps a data payload in the success envelope every DSM reply
// carries.
func simEnvelope(data any) []byte {
	inner, _ := json.Marshal(data)
	return append([]byte(`{"success":true,"data":`), append(inner, '}')...)
}

type simShareLink struct {
	ID  string `json:"id"`
	URL string `json:"url"`
}

// simTree is the simulated NAS's folder tree, keyed by the canonical
// share-relative path the tools pass on the wire. A folder not in the map
// lists empty — the tree walk terminates on it the way a real empty folder
// would.
var simTree = map[string][]fsFileEntry{
	"/downloads": {
		simDir("movies", "/downloads/movies"),
		simDir("music", "/downloads/music"),
		simFile("debian-13.iso", "/downloads/debian-13.iso", 4_300_000_000),
		simFile("movie.torrent", "/downloads/movie.torrent", 78_000),
	},
	"/downloads/movies": {
		simFile("Inception.2010.1080p.BluRay.mkv", "/downloads/movies/Inception.2010.1080p.BluRay.mkv", 8_900_000_000),
		simFile("Arrival.2016.1080p.BluRay.mkv", "/downloads/movies/Arrival.2016.1080p.BluRay.mkv", 2_100_000_000),
	},
	"/downloads/music": {
		simFile("Album One - 01 Midnight Signal.flac", "/downloads/music/Album One - 01 Midnight Signal.flac", 42_000_000),
		simFile("Album One - 02 Paper Lanterns.flac", "/downloads/music/Album One - 02 Paper Lanterns.flac", 38_000_000),
	},
	"/media": {
		simDir("photos", "/media/photos"),
		simDir("series", "/media/series"),
	},
	"/media/photos": {
		simFile("sim-lake.jpg", "/media/photos/sim-lake.jpg", 3_400_000),
	},
	"/media/series": {
		simDir("Simulated Show", "/media/series/Simulated Show"),
	},
	"/media/series/Simulated Show": {
		simFile("S03E04 The Sim Has Begun.mkv", "/media/series/Simulated Show/S03E04 The Sim Has Begun.mkv", 1_800_000_000),
	},
	"/home": {
		simDir("documents", "/home/documents"),
	},
	"/home/documents": {
		simFile("notes.md", "/home/documents/notes.md", 12_000),
	},
}

// simShares is the top-level listing: the three shared folders.
func simShares() []fsFileEntry {
	return []fsFileEntry{
		simDir("downloads", "/downloads"),
		simDir("media", "/media"),
		simDir("home", "/home"),
	}
}

// simListFolder answers one folder's listing; an unknown folder lists empty.
func simListFolder(path string) []fsFileEntry {
	p := "/" + strings.Trim(strings.TrimSpace(path), "/")
	return simTree[p]
}

func simDir(name, path string) fsFileEntry {
	e := fsFileEntry{Name: name, Path: path, IsDir: true}
	e.Additional.Time.Mtime = simMtime
	return e
}

func simFile(name, path string, size int64) fsFileEntry {
	e := fsFileEntry{Name: name, Path: path}
	e.Additional.Size = size
	e.Additional.Time.Mtime = simMtime
	return e
}

// simTasks are the Download Station's tasks: one per bucket the ds_list
// filter knows, so every state the tool reports is exercised.
func simTasks() []dsTask {
	full := int64(24_600_000_000)
	return []dsTask{
		{
			ID: "dbid_sim_1", Title: "Inception.2010.1080p.BluRay.mkv", Status: "downloading", Size: 8_900_000_000,
			Additional: dsAdditional{
				Transfer: dsTransfer{SizeDownloaded: 3_200_000_000, SpeedDownload: 12_582_912},
				Detail:   dsDetail{Destination: "downloads/movies"},
			},
		},
		{
			ID: "dbid_sim_2", Title: "debian-13.iso", Status: "waiting", Size: 4_300_000_000,
			Additional: dsAdditional{Detail: dsDetail{Destination: "downloads"}},
		},
		{
			ID: "dbid_sim_3", Title: "Arrival.2016.2160p.BluRay.mkv", Status: "finished", Size: full,
			Additional: dsAdditional{
				Transfer: dsTransfer{SizeDownloaded: full},
				Detail:   dsDetail{Destination: "downloads/movies"},
			},
		},
		{
			ID: "dbid_sim_4", Title: "Album One [flac]", Status: "paused", Size: 80_000_000,
			Additional: dsAdditional{Detail: dsDetail{Destination: "downloads/music"}},
		},
	}
}
