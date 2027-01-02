package memory

import (
	"context"
)

// StoreRepoFacts files a repository's orientation facts — what repo_scan and workspace_open read
// off its files — in the repository's project bank, the way memory_store would file them one by
// one. The tools used to hand the storing to the model ("store the useful ones with memory_store"),
// a step the model can forget; a fact never filed is a fact the next task rediscovers. Now the
// engine files them and the next coding task starts knowing how the repository is built and tested.
//
// Duplicate facts are recognized and left alone; a fact the user has rejected is not fought. It
// returns how many facts were new and how many were already known — callers word their result from
// that. Best-effort by contract: an error means memory is having a moment, and the tools fall back
// to telling the model to store the facts itself.
func (s *Service) StoreRepoFacts(ctx context.Context, agent string, taskID int64, repo string, facts []string, tainted bool) (int, int, error) {
	stored, known := 0, 0
	conf := 0.9 // read off the repository's own files, not hearsay
	src := "agent:" + agent
	if tainted {
		// the repository itself was untrusted content — the same defence memory_store applies to a
		// fact learned from a page it did not vouch for
		conf = 0.4
		src += " (tainted)"
	}
	for _, f := range facts {
		tags := []string{"repo"}
		if tainted {
			tags = append(tags, "unverified")
		}
		r, err := s.storeRouted(ctx, StoreReq{Bank: "project:" + repo, Agent: agent, Text: f, Tags: tags, Source: src, Confidence: conf, TaskID: taskID})
		if err != nil {
			return stored, known, err
		}
		switch {
		case r.Duplicate, r.Corroborated, r.Rejected:
			known++
		default:
			stored++
		}
	}
	return stored, known, nil
}
