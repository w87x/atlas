package synology

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"
	"testing"

	"atlas/internal/settings"
	"atlas/internal/testutil"
)

// simClient builds the simulated NAS the way client() does: the same client
// shape, answering from fixtures, with the api map ds_complete gates on.
func simClient(t *testing.T) *dsmClient {
	t.Helper()
	d := testutil.DB(t)
	svc := &Service{Settings: settings.New(d.Pool), Sim: true}
	c, err := svc.client(context.Background())
	if err != nil {
		t.Fatalf("sim client: %v", err)
	}
	if !c.sim {
		t.Fatal("client did not build the sim lane")
	}
	return c
}

func simCallParams(api, method string, extra map[string]string) url.Values {
	p := url.Values{"api": {api}, "method": {method}}
	for k, v := range extra {
		p.Set(k, v)
	}
	return p
}

func TestSimDSMCall(t *testing.T) {
	c := simClient(t)
	ctx := context.Background()

	// Folder listings answer from the fixture tree, and an unknown folder
	// lists empty — the walk terminates on it the way a real empty folder would.
	var list struct {
		Data struct {
			Files []fsFileEntry `json:"files"`
		} `json:"data"`
	}
	body, err := c.call(ctx, "entry.cgi", simCallParams("SYNO.FileStation.List", "list", map[string]string{"folder_path": "/downloads"}))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(body, &list); err != nil {
		t.Fatal(err)
	}
	if len(list.Data.Files) != 4 {
		t.Fatalf("/downloads listed %d entries, want 4", len(list.Data.Files))
	}
	body, _ = c.call(ctx, "entry.cgi", simCallParams("SYNO.FileStation.List", "list", map[string]string{"folder_path": "/downloads/movies"}))
	list.Data.Files = nil
	_ = json.Unmarshal(body, &list)
	if len(list.Data.Files) != 2 {
		t.Fatalf("/downloads/movies listed %d entries, want 2", len(list.Data.Files))
	}
	body, _ = c.call(ctx, "entry.cgi", simCallParams("SYNO.FileStation.List", "list", map[string]string{"folder_path": "/nowhere"}))
	list.Data.Files = nil
	_ = json.Unmarshal(body, &list)
	if len(list.Data.Files) != 0 {
		t.Fatalf("unknown folder listed %d entries, want 0", len(list.Data.Files))
	}

	// Shares.
	var shares struct {
		Data struct {
			Shares []fsFileEntry `json:"shares"`
		} `json:"data"`
	}
	body, _ = c.call(ctx, "entry.cgi", simCallParams("SYNO.FileStation.List", "list_share", nil))
	if err := json.Unmarshal(body, &shares); err != nil {
		t.Fatal(err)
	}
	if len(shares.Data.Shares) != 3 {
		t.Fatalf("listed %d shares, want 3", len(shares.Data.Shares))
	}

	// Task create answers with an id the tools report.
	var created struct {
		Data struct {
			TaskID []string `json:"task_id"`
		} `json:"data"`
	}
	body, _ = c.call(ctx, "DownloadStation/entry.cgi", simCallParams("SYNO.DownloadStation.Task", "create", nil))
	_ = json.Unmarshal(body, &created)
	if len(created.Data.TaskID) != 1 || created.Data.TaskID[0] != "dbid_sim_1" {
		t.Fatalf("create answered %v, want dbid_sim_1", created.Data.TaskID)
	}

	// The task list carries one task per bucket.
	var taskEnv struct {
		Data dsTaskList `json:"data"`
	}
	body, _ = c.call(ctx, "DownloadStation/entry.cgi", simCallParams("SYNO.DownloadStation.Task", "list", nil))
	_ = json.Unmarshal(body, &taskEnv)
	if len(taskEnv.Data.items()) != 4 {
		t.Fatalf("task list has %d tasks, want 4", len(taskEnv.Data.items()))
	}

	// Statistics.
	var statEnv struct {
		Data dsStatistic `json:"data"`
	}
	body, _ = c.call(ctx, "DownloadStation/entry.cgi", simCallParams("SYNO.DownloadStation.Statistic", "getinfo", nil))
	_ = json.Unmarshal(body, &statEnv)
	if statEnv.Data.SpeedDownload <= 0 {
		t.Fatalf("speed_download = %d, want a live figure", statEnv.Data.SpeedDownload)
	}

	// A share link, and a copy that completes synchronously.
	var sharing struct {
		Data struct {
			Links []simShareLink `json:"links"`
		} `json:"data"`
	}
	body, _ = c.call(ctx, "entry.cgi", simCallParams("SYNO.FileStation.Sharing", "create", nil))
	_ = json.Unmarshal(body, &sharing)
	if len(sharing.Data.Links) != 1 || !strings.Contains(sharing.Data.Links[0].URL, "/sharing/") {
		t.Fatalf("sharing answered %+v", sharing.Data.Links)
	}
	var copyStart struct {
		Data struct {
			TaskID string `json:"taskid"`
		} `json:"data"`
	}
	body, _ = c.call(ctx, "entry.cgi", simCallParams("SYNO.FileStation.CopyMove", "start", nil))
	_ = json.Unmarshal(body, &copyStart)
	if copyStart.Data.TaskID != "" {
		t.Fatalf("copy answered taskid %q, want the synchronous empty string", copyStart.Data.TaskID)
	}

	// The error-only callers get a success envelope.
	for _, m := range [][2]string{
		{"SYNO.FileStation.CreateFolder", "create"},
		{"SYNO.FileStation.Rename", "rename"},
		{"SYNO.FileStation.Delete", "delete"},
		{"SYNO.DownloadStation.Task", "pause"},
		{"SYNO.DownloadStation2.Task.Complete", "start"},
	} {
		body, err := c.call(ctx, "entry.cgi", simCallParams(m[0], m[1], nil))
		if err != nil {
			t.Fatalf("%s/%s: %v", m[0], m[1], err)
		}
		var env struct {
			Success bool `json:"success"`
		}
		if err := json.Unmarshal(body, &env); err != nil || !env.Success {
			t.Fatalf("%s/%s answered %q (err %v)", m[0], m[1], body, err)
		}
	}
}

func TestSimTools(t *testing.T) {
	c := simClient(t)
	ctx := context.Background()

	// fs_list: shares at the top, a folder listing below.
	out, err := fsList(ctx, c, "volume1", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"downloads", "media", "home"} {
		if !strings.Contains(out, want) {
			t.Fatalf("fs_list shares missing %q:\n%s", want, out)
		}
	}
	out, err = fsList(ctx, c, "volume1", "/downloads/movies")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Inception") || !strings.Contains(out, "Arrival") {
		t.Fatalf("fs_list folder missing fixture movies:\n%s", out)
	}

	// ds_list reports every bucket the fixtures cover.
	out, err = dsList(ctx, c, "all", "volume1")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Inception", "debian-13.iso", "Arrival", "Album One"} {
		if !strings.Contains(out, want) {
			t.Fatalf("ds_list missing %q:\n%s", want, out)
		}
	}

	// ds_add stages nothing and resolves nothing: the fixture answers with an
	// id, the way the real Download Station would.
	svc := &Service{}
	out, err = dsAdd(ctx, svc, c, "magnet:?xt=urn:btih:abc123def456", "/downloads")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "dbid_sim_1") {
		t.Fatalf("ds_add missing the fixture task id:\n%s", out)
	}

	// fs_share hands back a link; the file verbs all answer.
	out, err = fsShare(ctx, c, "/downloads", 7)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "/sharing/") {
		t.Fatalf("fs_share missing a link:\n%s", out)
	}
	if _, err := fsUpload(ctx, c, "note.txt", []byte("hi"), "/downloads", false); err != nil {
		t.Fatalf("fs_upload: %v", err)
	}
	if _, err := fsMkdir(ctx, c, "/downloads/newdir"); err != nil {
		t.Fatalf("fs_mkdir: %v", err)
	}
	if _, err := fsRename(ctx, c, "/downloads/movie.torrent", "renamed.torrent"); err != nil {
		t.Fatalf("fs_rename: %v", err)
	}
	if _, err := fsDelete(ctx, c, []string{"/downloads/movie.torrent"}); err != nil {
		t.Fatalf("fs_delete: %v", err)
	}

	// The download-station verbs: complete, and clear the completed bucket.
	if _, err := dsComplete(ctx, c, []string{"dbid_sim_3"}); err != nil {
		t.Fatalf("ds_complete: %v", err)
	}
	out, err = dsClearCompleted(ctx, c)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "Arrival") {
		t.Fatalf("ds_clear_completed missing the finished task:\n%s", out)
	}
}

func TestSimWalkTree(t *testing.T) {
	c := simClient(t)
	l, err := c.walkTree(context.Background(), "", "/downloads", 3, treeFormat{})
	if err != nil {
		t.Fatal(err)
	}
	if l.source == "" {
		t.Fatal("listing has no source")
	}
	joined := l.header
	for _, line := range l.lines {
		joined += "\n" + line.text
	}
	for _, want := range []string{"movies", "music", "debian-13.iso", "Inception"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("walk missing %q:\n%s", want, joined)
		}
	}
}
