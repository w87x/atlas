package secrets

import (
	"context"
	"fmt"
	"strings"

	"encoding/json"

	"atlas/internal/tools"
)

// RegisterTools adds the vault tool. secret_list is base: knowing which cards exist is as core
// as knowing which banks exist — without it the model cannot even offer the user the option of
// a card instead of asking for the raw credential.
func RegisterTools(reg *tools.Registry, s *Store) {
	reg.Register(
		&tools.Tool{
			Name: "secret_list", Category: "secrets", Base: true, Risk: tools.RiskRead,
			Description: "List the secret cards the user keeps: name and description only, never the value. " +
				"Where a field accepts a secret (browser_type text), reference the card as secret:<name> — the real value is put in at execution time and you never see it. " +
				"If a needed card does not exist, ask the user to create it in Settings → Secrets; never ask them to paste a credential into the chat.",
			Params: tools.Obj(""),
			Run: func(ctx context.Context, _ *tools.Env, _ json.RawMessage) (string, error) {
				cs, err := s.List(ctx)
				if err != nil {
					return "", err
				}
				if len(cs) == 0 {
					return "No secret cards exist yet. The user can create one in Settings → Secrets.", nil
				}
				var sb strings.Builder
				for _, c := range cs {
					fmt.Fprintf(&sb, "- %s", c.Name)
					if c.Description != "" {
						sb.WriteString(" — " + c.Description)
					}
					sb.WriteByte('\n')
				}
				sb.WriteString("Use secret:<name> where a field accepts a secret (browser_type text). The value itself is never shown to you.\n")
				return sb.String(), nil
			},
		},
	)
}
