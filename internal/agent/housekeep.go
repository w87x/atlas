package agent

import "context"

// Housekeep drives the engine's self-throttled daily passes: merging skills that teach the same
// procedure, distilling recurring work into a skill, and suggesting what to do with stale chats (see
// skilluse.go and chathouse.go). Each pass enforces its own "at most once a day" through settings
// timestamps, so calling this is cheap when nothing is due.
func (e *Engine) Housekeep(ctx context.Context) {
	e.tidySkills(ctx)
	e.learnRecurringSkills(ctx)
	e.housekeepChats(ctx)
}
