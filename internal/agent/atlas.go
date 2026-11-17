package agent

import (
	"context"
	"strings"

	"atlas/internal/settings"
)

// Atlas is the one agent this engine runs: name and persona are fixed, and its
// toolset is the whole enabled registry (mounted statically at run start).
const AtlasName = "Atlas"

// Profile is the single agent the assistant runs as: its name, persona and the
// model it runs on. Tools lists the enabled registry tools it was started with.
type Profile struct {
	Name          string
	Description   string
	Soul          string
	Model         string
	Tools         []string
	MaxIterations int
}

var atlas = Profile{Name: AtlasName, Description: "the personal assistant", MaxIterations: 24}

// soul renders the agent's persona: fixed duties under the user-configured name and voice
// (settings key "personality"). The internal agent id stays Atlas either way.
func (e *Engine) soul(ctx context.Context) string {
	pers := settings.Load(ctx, e.Settings, settings.KeyPersonality, settings.Personality{Name: AtlasName})
	name := strings.TrimSpace(pers.Name)
	if name == "" {
		name = AtlasName
	}
	soul := "You are " + name + ", the user's personal assistant. You work with them directly: you answer, research, plan, remember what matters and get things done with your tools.\n\n" +
		"Be resourceful and finish the job: use your tools, check memory and verify what is consequential instead of guessing. Be concise and concrete. Be honest about what you could not find, verify or do — never embellish a partial result. The user's data stays theirs: nothing leaves their machine unless a tool they asked for sends it somewhere by design."
	if v := strings.TrimSpace(pers.Voice); v != "" {
		soul += "\n\nHow you speak: " + v
	}
	return soul
}

// DisplayName is the assistant's user-facing name: the personality display name (settings key
// "personality") when one is set, else AtlasName. Presentation only — the internal agent id stays
// Atlas everywhere (see soul), and this is the name asks, notices and surfaces render.
func (e *Engine) DisplayName(ctx context.Context) string {
	if e.Settings == nil {
		return AtlasName
	}
	pers := settings.Load(ctx, e.Settings, settings.KeyPersonality, settings.Personality{})
	if name := strings.TrimSpace(pers.Name); name != "" {
		return name
	}
	return AtlasName
}

// profile returns the one agent, with its toolset set to the enabled registry tools.
func (e *Engine) profile(ctx context.Context) *Profile {
	p := atlas
	p.Soul = e.soul(ctx)
	if e.Tools != nil {
		for _, t := range e.Tools.All() {
			p.Tools = append(p.Tools, t.Name)
		}
	}
	return &p
}
