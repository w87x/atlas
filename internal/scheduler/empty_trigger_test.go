package scheduler

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"atlas/internal/tools"
)

func TestCreateScheduledCronWithEmptyOptionalTrigger(t *testing.T) {
	s, _ := setup(t)
	ctx := context.Background()
	reg := tools.NewRegistry(nil)
	RegisterTools(reg, s)
	create, _ := reg.Get("cron_create")
	args := json.RawMessage(`{"name":"Power Outage Daily Check","expr":"0 7 * * *","prompt":"Check for outages and notify if needed","trigger":{"tracker":"","kinds":[]}}`)
	result, err := create.Run(ctx, &tools.Env{}, args)
	if err != nil {
		t.Fatalf("create failed: %v", err)
	}
	if strings.Contains(result, "fires on") {
		t.Fatalf("reported a nonexistent tracker trigger: %s", result)
	}
	var found bool
	for _, c := range mustCrons(t, s) {
		if c.Name == "Power Outage Daily Check" {
			found = true
			if c.Trigger != nil || c.NextRun == nil || c.Expr != "0 7 * * *" {
				t.Fatalf("wrong scheduled job: %+v", c)
			}
		}
	}
	if !found {
		t.Fatal("job not saved")
	}
}
func TestCreateDoesNotIgnoreIncompleteEventTrigger(t *testing.T) {
	s, _ := setup(t)
	reg := tools.NewRegistry(nil)
	RegisterTools(reg, s)
	create, _ := reg.Get("cron_create")
	for _, raw := range []string{`{"name":"a","expr":"@daily","prompt":"p","trigger":{"tracker":"","kinds":["changed"]}}`, `{"name":"b","expr":"@daily","prompt":"p","trigger":{"column":"status"}}`, `{"name":"c","prompt":"p","trigger":{"tracker":"","kinds":[]}}`} {
		if _, err := create.Run(context.Background(), &tools.Env{}, json.RawMessage(raw)); err == nil || !strings.Contains(err.Error(), "tracker") {
			t.Fatalf("accepted incomplete trigger %s: %v", raw, err)
		}
	}
}
