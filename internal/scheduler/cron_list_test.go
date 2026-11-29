package scheduler

import (
	"atlas/internal/tools"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func TestCronListFullPromptPagingAndDisabledState(t *testing.T) {
	s, _ := setup(t)
	ctx := context.Background()
	prompt := strings.Repeat("instruction ", 40) + "KEEP THIS END"
	id, err := s.SaveCron(ctx, Cron{Name: "Long", Expr: "@daily", Prompt: prompt, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	reg := tools.NewRegistry(nil)
	RegisterTools(reg, s)
	tl, _ := reg.Get("cron_list")
	run := func(args string) string {
		v, e := tl.Run(ctx, &tools.Env{}, json.RawMessage(args))
		if e != nil {
			t.Fatal(e)
		}
		return v
	}
	list := run(`{}`)
	if !strings.Contains(list, "preview; use cron_list") || strings.Contains(list, "KEEP THIS END") {
		t.Fatal(list)
	}
	full := run(fmt.Sprintf(`{"id":%d}`, id))
	if !strings.Contains(full, "KEEP THIS END") {
		t.Fatal(full)
	}
	page := run(fmt.Sprintf(`{"id":%d,"limit":20}`, id))
	if !strings.Contains(page, "offset=20") {
		t.Fatal(page)
	}
	off := false
	if _, err = s.UpdateCron(ctx, id, CronPatch{Enabled: &off}); err != nil {
		t.Fatal(err)
	}
	if got := run(fmt.Sprintf(`{"id":%d}`, id)); !strings.Contains(got, "enabled=false next=-") {
		t.Fatal(got)
	}
}
func TestCronUpdateCanClearTriggerWithoutLosingSchedule(t *testing.T) {
	s, _ := setup(t)
	ctx := context.Background()
	_, err := s.DB.Exec(ctx, `INSERT INTO trackers(name,key_col,columns) VALUES('Watch','id','[{"name":"id","type":"text"}]')`)
	if err != nil {
		t.Fatal(err)
	}
	id, err := s.SaveCron(ctx, Cron{Name: "Both", Expr: "@daily", Prompt: "check", Enabled: true, Trigger: &Trigger{Tracker: "Watch"}})
	if err != nil {
		t.Fatal(err)
	}
	reg := tools.NewRegistry(nil)
	RegisterTools(reg, s)
	tl, _ := reg.Get("cron_update")
	if _, err = tl.Run(ctx, &tools.Env{}, json.RawMessage(fmt.Sprintf(`{"id":%d,"clear_trigger":true}`, id))); err != nil {
		t.Fatal(err)
	}
	jobs := mustCrons(t, s)
	for _, j := range jobs {
		if j.ID == id {
			if j.Trigger != nil || j.Expr != "@daily" {
				t.Fatalf("job %+v", j)
			}
			return
		}
	}
	t.Fatal("job missing")
}
func TestCronMutationsRejectMissingID(t *testing.T) {
	s, _ := setup(t)
	ctx := context.Background()
	if _, err := s.SaveCron(ctx, Cron{ID: 987654, Name: "Missing", Expr: "@daily", Prompt: "test", Enabled: true}); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("save missing: %v", err)
	}
	if err := s.DeleteCron(ctx, 987654); err == nil || !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("delete missing: %v", err)
	}
}
