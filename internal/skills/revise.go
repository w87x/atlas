package skills

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// Skills improve by failing: when a task a skill was injected into goes badly, the skill should learn
// that instead of staying the same until the next identical failure. Revise hands the old SKILL.md plus
// a report of the bad run to the main model and saves the rewritten skill in place — same row, so dir,
// source, pins and any pre-adaptation original survive — keeping the library one procedure per job.

const revisePrompt = `You revise an "agent skill" (a SKILL.md instruction file) after a task that was given it went badly. The failure is the lesson: rewrite the skill so the next run survives it.

Rules:
- Keep the YAML frontmatter, and keep its name EXACTLY as it is — the revision replaces this skill, it must not fork into a second one. The description may be corrected, including to say when the skill does not apply.
- Keep the substance that works: purpose, steps, decision rules, checks, gotchas, examples, output formats. Do not shorten or invent content.
- Fix what failed: correct, reorder or add the steps that led the run astray, and note the pitfall the run hit (as a guard or a "do not") so the next run avoids it.
- If the failure was not the skill's fault (the task was stopped from outside, or could not be done at all), keep the skill as it is: output its body exactly as given.
- References to bundled files (scripts/, references/) stay relative paths; they are loadable with skill_load(file=...).
- Output ONLY the complete revised SKILL.md (frontmatter included), no commentary, no code fence around it.`

// Revise rewrites one skill after a run it was injected into went badly. report is the engine's account
// of what happened (what was asked, how the run ended, the agent's own words). It returns the new body
// and whether it actually changed; a revision that kept the skill as it was is not saved or noted.
// The signature is what the agent package's skillReviser interface (internal/agent/skillrevise.go)
// asserts on the store, since the agent package cannot import this one.
func (s *Store) Revise(ctx context.Context, name, agentName string, taskID int64, report string) (string, bool, error) {
	if s.LLM == nil || !s.LLM.HasChat(ctx) {
		return "", false, errors.New("no chat model configured")
	}
	k, err := s.Get(ctx, name)
	if err != nil {
		return "", false, err
	}
	out, err := s.rewriteSkill(ctx, *k, k.Body+"\n\n———\n\nA task this skill was injected into went badly:\n\n"+report)
	if err != nil {
		return "", false, err
	}
	if out == k.Body {
		return out, false, nil // the model judged the failure was not the skill's; nothing to save
	}
	fixed := *k
	fixed.Body = out
	_, fm := ParseFrontmatter(out)
	fixed.Description = fm["description"]
	if strings.TrimSpace(fixed.Description) == "" {
		fixed.Description = k.Description
	}
	if _, err := s.Save(ctx, fixed); err != nil {
		return "", false, err
	}
	s.NoteUse(ctx, k.Name, agentName, taskID, "revised")
	return out, true, nil
}

// rewriteSkill is one revise-model call with adapt.go's discipline: a fenced reply is tolerated,
// frontmatter is required, the name must survive (one repair pass before giving up — a revision that
// renames the skill would fork it), and foreign platform names are scrubbed as a last line of defence.
func (s *Store) rewriteSkill(ctx context.Context, k Skill, in string) (string, error) {
	out, err := s.LLM.Complete(ctx, "", revisePrompt, in, false)
	if err != nil {
		return "", err
	}
	if out, err = cleanSkillMD(out); err != nil {
		return "", err
	}
	if _, fm := ParseFrontmatter(out); SafeName(fm["name"]) != k.Name {
		// one repair pass: the revision must replace the skill, not fork it
		fix, ferr := s.LLM.Complete(ctx, "", revisePrompt+"\nThe previous attempt changed the skill's name; it must stay "+k.Name+".", out, false)
		if ferr != nil {
			return "", fmt.Errorf("revision of %q would rename it", k.Name)
		}
		if fix, ferr = cleanSkillMD(fix); ferr != nil {
			return "", ferr
		}
		_, fmf := ParseFrontmatter(fix)
		if SafeName(fmf["name"]) != k.Name {
			return "", fmt.Errorf("revision of %q would rename it", k.Name)
		}
		out = fix
	}
	return scrubPlatforms(out), nil
}

// cleanSkillMD trims a reply and unwraps a markdown code fence around it.
func cleanSkillMD(out string) (string, error) {
	out = strings.TrimSpace(out)
	if m := fenceRe.FindStringSubmatch(out); m != nil {
		out = strings.TrimSpace(m[1])
	}
	if !strings.HasPrefix(out, "---") {
		return "", errors.New("the model did not return a SKILL.md with frontmatter")
	}
	return out, nil
}
