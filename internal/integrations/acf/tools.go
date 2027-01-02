package acf

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"atlas/internal/textutil"
	"atlas/internal/tools"
)

// RegisterTools installs cf_cache: the solver's cache surface — what the
// atlas database holds per host (clearance, cookies, attempts) and how to
// drop it. Clearing is how a host that keeps answering like a wall despite a
// stored clearance gets solved again; attempts is the solve history, the read
// side of what the engine chain logged.
func RegisterTools(reg *tools.Registry, s *Service) {
	reg.Register(&tools.Tool{
		Name: "cf_cache", Category: "web", Risk: tools.RiskRead,
		Description: "Inspect and manage the acf solver's cache — the cf_clearance tokens, cookies and solve attempts it keeps per host in the atlas database, which the web_fetch ladder's solver reuses until a clearance expires. action=sites lists the cached hosts (clearance expiry, hit counts); action=clear drops cookies and clearance for a host so the next fetch solves again; action=invalidate drops only the stored clearance; action=cookies dumps a host's stored cookies; action=attempts shows a host's recent solve attempts (engine, outcome, duration). Use clear when a site keeps answering like a wall despite a stored clearance.",
		Params: tools.Obj("action",
			tools.Enum("action", "what to do", "sites", "clear", "invalidate", "cookies", "attempts"),
			tools.Str("host", "host or URL (for clear, invalidate, cookies, attempts)")),
		Run: func(ctx context.Context, env *tools.Env, raw json.RawMessage) (string, error) {
			a, err := tools.Decode[struct {
				Action string `json:"action"`
				Host   string `json:"host"`
			}](raw)
			if err != nil {
				return "", err
			}
			switch strings.ToLower(strings.TrimSpace(a.Action)) {
			case "", "sites":
				sites, err := s.Sites(ctx)
				if err != nil {
					return "", err
				}
				if len(sites) == 0 {
					return "No cached sites yet — a host appears here once the solver has cleared it.", nil
				}
				var sb strings.Builder
				fmt.Fprintf(&sb, "Cached sites (%d):\n", len(sites))
				for _, si := range sites {
					exp := "session"
					if !si.Expires.IsZero() {
						if d := time.Until(si.Expires); d <= 0 {
							exp = "expired"
						} else {
							exp = d.Round(time.Minute).String() + " left"
						}
					}
					fmt.Fprintf(&sb, "- %s: clearance %s (%s), %d cookie(s), %d hit(s), solved %s\n",
						si.Host, si.Clearance, exp, si.Cookies, si.Hits, si.Obtained.Local().Format(time.RFC3339))
					if si.UserAgent != "" {
						fmt.Fprintf(&sb, "  UA: %s\n", si.UserAgent)
					}
				}
				sb.WriteString("Use action=clear with a host to make the next fetch solve it again.")
				return sb.String(), nil
			case "clear", "invalidate", "cookies", "attempts":
				host := hostOf(a.Host)
				if host == "" {
					return "", fmt.Errorf("action %s needs a host or URL", a.Action)
				}
				switch a.Action {
				case "clear":
					if err := s.ClearSite(ctx, host); err != nil {
						return "", err
					}
					return fmt.Sprintf("Cleared cookies and clearance for %s — the next fetch solves it again.", host), nil
				case "invalidate":
					if err := s.InvalidateClearance(ctx, host); err != nil {
						return "", err
					}
					return fmt.Sprintf("Dropped the stored clearance for %s (cookies kept).", host), nil
				case "attempts":
					atts, err := s.Attempts(ctx, host, 20)
					if err != nil {
						return "", err
					}
					if len(atts) == 0 {
						return fmt.Sprintf("No solve attempts recorded for %s yet.", host), nil
					}
					var sb strings.Builder
					fmt.Fprintf(&sb, "Recent solve attempts for %s (latest first):\n", host)
					for _, at := range atts {
						fmt.Fprintf(&sb, "- %s: %s (%d ms, %s)", at.At.Local().Format(time.RFC3339), at.Engine, at.MS, at.Status)
						if at.Note != "" {
							fmt.Fprintf(&sb, " — %s", textutil.Cut(at.Note, 160))
						}
						sb.WriteString("\n")
					}
					return sb.String(), nil
				default: // cookies
					cks, err := s.Cookies(ctx, host)
					if err != nil {
						return "", err
					}
					if len(cks) == 0 {
						return fmt.Sprintf("No cookies stored for %s.", host), nil
					}
					var sb strings.Builder
					fmt.Fprintf(&sb, "Cookies for %s (%d):\n", host, len(cks))
					for _, c := range cks {
						exp := "session"
						if !c.Expires.IsZero() {
							exp = c.Expires.Format(time.RFC3339)
						}
						fmt.Fprintf(&sb, "- %s=%s (expires %s)\n", c.Name, c.Value, exp)
					}
					return sb.String(), nil
				}
			}
			return "", fmt.Errorf("unknown action %q (sites, clear, invalidate, cookies, attempts)", a.Action)
		},
	})
}
