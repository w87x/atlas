package app

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"atlas/internal/llm"
)

// Doctor: one self-diagnostic of the whole system. Every page shows a slice of the truth — the status
// bar's LEDs, the metrics on this page, per-integration status calls — but nothing answers "is everything
// okay?". Doctor runs the checks that question needs, cheap-and-local ones first and network ones last,
// and reports each as a named finding. It never fails as a whole: a broken check shows up as a finding
// that is not ok, so the report can always be rendered.

// DoctorCheck is one finding. OK is the binary verdict; Detail says what was measured, in the
// success case as well as the failure case — "12 migrations applied" tells the user as much as
// "unreachable: connection refused" does.
type DoctorCheck struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

// DoctorReport is the full run: the checks in execution order (local first, network last).
type DoctorReport struct {
	Checks []DoctorCheck `json:"checks"`
}

// doctorTimeout bounds the whole run even if a caller hands over a context that never ends: the UI
// wants an answer, not a hang.
const doctorTimeout = 30 * time.Second

// providerProbeTimeout bounds one provider reachability probe. The probes run concurrently, so the
// whole report waits at most this long on the slowest endpoint.
const providerProbeTimeout = 8 * time.Second

// Doctor runs every check and returns the report. It cannot fail: a panicking or erroring check
// becomes a not-ok finding (a diagnostic that dies on the illness it was asked to find is worse
// than useless, it looks like a healthy "no problems found").
func (a *App) Doctor(ctx context.Context) DoctorReport {
	ctx, cancel := context.WithTimeout(ctx, doctorTimeout)
	defer cancel()
	rep := DoctorReport{Checks: []DoctorCheck{}}
	add := func(name string, ok bool, detail string) {
		rep.Checks = append(rep.Checks, DoctorCheck{Name: name, OK: ok, Detail: detail})
	}
	// safe runs one check, converting a panic into a not-ok finding so one bad subsystem
	// cannot take the report (and with it the RPC) down.
	safe := func(name string, f func() (bool, string)) {
		ok, detail := false, "check crashed"
		func() {
			defer func() {
				if r := recover(); r != nil {
					ok, detail = false, fmt.Sprintf("check panicked: %v", r)
				}
			}()
			ok, detail = f()
		}()
		add(name, ok, detail)
	}

	// the provider probes are the only slow part, and they run concurrently with each other — start
	// them first so the local checks below happen inside their round-trip time, then collect
	providerChecks := a.startProviderProbes(ctx)

	// ── local, in-process ──
	safe("runtime", func() (bool, string) {
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return true, fmt.Sprintf("%d goroutines · heap %s", runtime.NumGoroutine(), humanBytes(int64(m.HeapAlloc)))
	})
	safe("database", func() (bool, string) {
		if a.DB == nil {
			return false, "not connected"
		}
		pctx, pcancel := context.WithTimeout(ctx, 3*time.Second)
		defer pcancel()
		if err := a.DB.Ping(pctx); err != nil {
			return false, "unreachable: " + err.Error()
		}
		// migrations all run at Connect, so a readable non-empty table is the "applied == available"
		// invariant holding; an empty or missing one means the schema never fully arrived
		var n int
		if err := a.DB.QueryRow(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&n); err != nil {
			return false, "schema unreadable: " + err.Error()
		}
		if n == 0 {
			return false, "no migrations applied"
		}
		vec := "pgvector off"
		if a.DB.VectorOn {
			vec = "pgvector on"
		} else if a.DB.Vector {
			vec = "pgvector available but not enabled"
		}
		return true, fmt.Sprintf("reachable · %d migrations applied · %s", n, vec)
	})
	if a.Cfg != nil && a.Cfg.DataDir != "" {
		safe("disk space", func() (bool, string) {
			var st syscall.Statfs_t
			if err := syscall.Statfs(a.Cfg.DataDir, &st); err != nil {
				return false, "cannot stat " + a.Cfg.DataDir + ": " + err.Error()
			}
			free := int64(st.Bavail) * int64(st.Bsize)
			total := int64(st.Blocks) * int64(st.Bsize)
			detail := fmt.Sprintf("%s free of %s on %s", humanBytes(free), humanBytes(total), a.Cfg.DataDir)
			if (total > 0 && free*20 < total) || free < 1<<30 { // under 5% or under 1 GiB
				return false, detail + " — running low"
			}
			return true, detail
		})
	}
	if a.LLM != nil {
		safe("models", func() (bool, string) {
			if !a.LLM.HasChat(ctx) {
				return false, "no chat model configured"
			}
			if down, reason, since := a.LLM.Down(); down {
				dur := time.Since(since).Round(time.Second)
				return false, fmt.Sprintf("unreachable since %s: %s", dur, reason)
			}
			return true, "routing to a reachable model"
		})
	}
	if a.Memory != nil {
		safe("memory loop", func() (bool, string) {
			st := a.MemoryStatus()
			detail := "idle"
			if st.Step != "" {
				detail = "running: " + st.Step
			}
			var failing []string
			for _, j := range st.Jobs {
				if j.Error != "" {
					failing = append(failing, j.Name)
				}
			}
			if len(failing) > 0 {
				return false, detail + " · failing: " + strings.Join(failing, ", ")
			}
			return true, detail
		})
	}

	// ── extension states, all read from memory ──
	if a.Ext.Browser != nil {
		safe("browser", func() (bool, string) {
			st, d := a.Ext.Browser.State()
			return st == "ok" || st == "standby", d
		})
	}
	if a.Ext.MCP != nil {
		safe("mcp servers", func() (bool, string) {
			c, tot := a.Ext.MCP.Counts()
			if tot == 0 {
				return true, "none configured"
			}
			return c == tot, fmt.Sprintf("%d of %d connected", c, tot)
		})
	}
	if a.Ext.Telegram != nil {
		safe("telegram", func() (bool, string) {
			st, d := a.Ext.Telegram.State()
			if st == "error" {
				return false, d
			}
			return true, d
		})
	}
	if a.Ext.Vault != nil {
		safe("obsidian", func() (bool, string) {
			ok, d := a.Ext.Vault.Configured(ctx)
			if !ok {
				return true, "not configured"
			}
			return true, d
		})
	}

	// ── network: the provider probes started above, collected now that everything local is done ──
	for _, c := range providerChecks() {
		add(c.Name, c.OK, c.Detail)
	}
	return rep
}

// startProviderProbes checks that every enabled provider's endpoint answers. It returns a collector
// that blocks until all probes finish; the doctor runs its local checks in the meantime. Each probe
// lists the provider's models through the same client the Models page uses, so a provider that
// answers with an auth error still counts as reachable — the endpoint is up, the key is not its job
// to verify here.
func (a *App) startProviderProbes(ctx context.Context) func() []DoctorCheck {
	if a.LLM == nil {
		return func() []DoctorCheck { return nil }
	}
	ps, err := a.LLM.Store().Providers(ctx)
	if err != nil {
		return func() []DoctorCheck { return []DoctorCheck{{Name: "providers", OK: false, Detail: err.Error()}} }
	}
	var enabled []llm.Provider
	for _, p := range ps {
		if p.Enabled && p.BaseURL != "" {
			enabled = append(enabled, p)
		}
	}
	if len(enabled) == 0 {
		return func() []DoctorCheck {
			return []DoctorCheck{{Name: "providers", OK: true, Detail: "none configured"}}
		}
	}
	out := make([]DoctorCheck, len(enabled))
	var wg sync.WaitGroup
	for i, p := range enabled {
		wg.Add(1)
		go func(i int, p llm.Provider) {
			defer wg.Done()
			defer func() {
				if r := recover(); r != nil {
					out[i] = DoctorCheck{Name: "provider " + p.Name, OK: false, Detail: fmt.Sprintf("probe panicked: %v", r)}
				}
			}()
			pctx, cancel := context.WithTimeout(ctx, providerProbeTimeout)
			defer cancel()
			key := ""
			for _, k := range p.Keys {
				if k.Enabled && key == "" {
					key = k.APIKey
				}
			}
			_, err := a.LLM.Client().ListModels(pctx, p.BaseURL, key)
			name := "provider " + p.Name
			if err == nil {
				out[i] = DoctorCheck{Name: name, OK: true, Detail: "endpoint answered"}
				return
			}
			var ae *llm.APIError
			if errors.As(err, &ae) { // the endpoint itself replied — reachable, just refusing this request
				out[i] = DoctorCheck{Name: name, OK: true, Detail: fmt.Sprintf("answered with HTTP %d", ae.Status)}
				return
			}
			out[i] = DoctorCheck{Name: name, OK: false, Detail: err.Error()}
		}(i, p)
	}
	return func() []DoctorCheck {
		wg.Wait()
		return out
	}
}

func humanBytes(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(b)/float64(div), "KMGTPE"[exp])
}
