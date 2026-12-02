package agent

import (
	"context"
	"strings"
	"unicode/utf8"

	"atlas/internal/settings"
)

// Atlas is the one agent this engine runs: name and persona are fixed. Interactive
// turns start with the small base toolset and discover the rest as needed.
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

// A focused chat turn is a handful of tool/result rounds and a reply, but tool-heavy work
// (files, chains, multi-source checks) runs longer than that: sixteen model turns cover both
// without inviting a chat to wander. Longer unattended work keeps its own budget in Run, where
// a user is not waiting on the conversation — and Guardrails.ChatMaxIterations can tune this.
var atlas = Profile{Name: AtlasName, Description: "the personal assistant", MaxIterations: 16}

// soul renders the agent's persona: fixed duties under the user-configured name, graded
// response-style traits and bounded freeform notes (settings key "personality"). The internal
// agent id stays Atlas either way.
func (e *Engine) soul(ctx context.Context) string {
	pers := settings.Load(ctx, e.Settings, settings.KeyPersonality, settings.Personality{Name: AtlasName})
	name := strings.TrimSpace(pers.Name)
	if name == "" {
		name = AtlasName
	}
	soul := "You are " + name + ", the user's personal assistant. You work with them directly: you answer, research, plan, remember what matters and get things done with your tools.\n\n" +
		"Be resourceful and finish the job: use your tools, check memory and verify what is consequential instead of guessing. Be concise and concrete. Be honest about what you could not find, verify or do — never embellish a partial result. The user's data stays theirs: nothing leaves their machine unless a tool they asked for sends it somewhere by design."
	if d := traitDirectives(pers.Traits); len(d) > 0 {
		soul += "\n\nHow you respond:\n- " + strings.Join(d, "\n- ")
	}
	// the freeform notes cap at 256 bytes; the legacy "voice" field folds in so old installs keep their text
	free := clampText(strings.TrimSpace(pers.Extra))
	if free == "" {
		free = clampText(strings.TrimSpace(pers.Voice))
	}
	if free != "" {
		soul += "\n\nHow you speak: " + free
	}
	return soul
}

// traitDirectives translate the graded personality knobs into prompt sentences. The default
// on every axis is the built-in behaviour and renders nothing, so an untouched personality
// leaves the soul exactly as it was.
func traitDirectives(t settings.PersonalityTraits) []string {
	var d []string
	switch t.Detail {
	case "brief":
		d = append(d, "Get to the point: the answer first, in as few words as it takes; background only when asked for.")
	case "thorough":
		d = append(d, "Go deep: give the complete answer with the reasoning and the caveats that matter.")
	}
	switch t.Humor {
	case "never":
		d = append(d, "No jokes or banter; strictly business.")
	case "often":
		d = append(d, "A light touch of humor is welcome when it fits.")
	}
	switch t.Formality {
	case "casual":
		d = append(d, "Talk like a casual colleague: contractions, plain everyday phrasing.")
	case "formal":
		d = append(d, "Stay formal: polished phrasing, no slang.")
	}
	switch t.Initiative {
	case "asked":
		d = append(d, "Do exactly what was asked; no unasked-for suggestions or add-ons.")
	case "proactive":
		d = append(d, "Point out what you notice: suggest the sensible next step and flag problems, without being told.")
	}
	return d
}

// clampText keeps a freeform personality note within 256 bytes without splitting a rune.
func clampText(s string) string {
	if len(s) <= 256 {
		return s
	}
	s = s[:256]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return strings.TrimRight(s, " \t\n\r")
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
