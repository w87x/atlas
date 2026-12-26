package agent

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"atlas/internal/llm"
)

func msgsOf(ms []Msg) []llm.Message {
	out := make([]llm.Message, len(ms))
	seen := 0
	for i := len(ms) - 1; i >= 0; i-- {
		out[i] = ms[i].Message
		if n := len(ms[i].ImageIDs); n > 0 {
			if seen++; seen <= keepImages { // placeholders (no bytes): the pictures that will be sent count toward the budget
				out[i].Images = make([]llm.Image, n)
			}
		}
	}
	return out
}

// keepImages is how many of the most recent picture-bearing messages are sent as pictures; older ones
// become a short note (a picture costs ~1k tokens every turn for as long as it stays in the history).
const keepImages = 3

// msgsForModel is msgsOf with the picture bytes loaded, for the request to the model.
func (e *Engine) msgsForModel(ctx context.Context, ms []Msg, window int64) []llm.Message {
	out := historyView(ms, window)
	seen := 0
	for i := len(ms) - 1; i >= 0; i-- {
		if len(ms[i].ImageIDs) == 0 {
			continue
		}
		seen++
		out[i].Images = nil
		if seen > keepImages || e.LoadImage == nil {
			out[i].Content = strings.TrimSpace(out[i].Content + "\n[an earlier image was attached here; it is no longer shown]")
			continue
		}
		var missing int
		for _, id := range ms[i].ImageIDs {
			mime, data, err := e.LoadImage(ctx, id)
			if err != nil || len(data) == 0 {
				missing++
				continue
			}
			out[i].Images = append(out[i].Images, llm.Image{MIME: mime, Data: data})
		}
		if missing > 0 {
			out[i].Content = strings.TrimSpace(out[i].Content + fmt.Sprintf("\n[%d attached image(s) could not be loaded]", missing))
		}
	}
	return out
}

// chat performs one model call with the concurrency semaphore, streaming
// deltas to the UI. onOverflow is invoked once on a context-length error.
// effort is the reasoning effort to request ("" = provider default). maxOut is
// the output ceiling for this call (0 = none: the endpoint's cap governs).
func (e *Engine) chat(ctx context.Context, modelRef, system string, history []Msg, specs []llm.ToolSpec, ar *activeRun, agent string, calib *float64, effort string, maxOut int, onOverflow func()) (*llm.Response, error) {
	var lastErr error
	overflowed := false
	uncapped := false // a length-truncated answer is regenerated once at the full cap
	ar.touch()
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			select {
			case <-time.After(time.Duration(attempt) * 1500 * time.Millisecond):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		msgs := append([]llm.Message{{Role: "system", Content: system}}, e.msgsForModel(ctx, history, ar.window.Load())...)
		sanitizeToolPairs(&msgs)
		queued := time.Now()
		var sem chan struct{}
		if !llm.IsBackground(ctx) {
			sem = e.sem()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		meta := &llm.CallMeta{Agent: agent, WaitMS: int(time.Since(queued).Milliseconds()), TaskID: ar.Info.TaskID, RunID: ar.Info.ID, ParentRun: ar.Info.ParentRun}
		est := llm.EstimateMessages(msgs) + llm.EstimateTools(specs)
		req := llm.Request{Messages: msgs, Tools: specs, ReasoningEffort: effort}
		if maxOut > 0 && !uncapped {
			req.MaxTokens = maxOut
		}
		// The gap between sending a request and the first token is the slowest part of a local
		// model (prompt processing — LM Studio calls it "preparing tokens") and it used to be a
		// blind spot: the run row said "thinking" with nothing moving. This marker opens it: the
		// UI counts the seconds since it arrived, and the first real delta closes it.
		e.Emit("run.delta", map[string]any{"run": ar.Info.ID, "agent": agent, "kind": "wait"})
		resp, err := e.LLM.Chat(llm.WithMeta(ctx, meta), modelRef, req, func(d llm.Delta) {
			if d.Reasoning != "" || d.Content != "" {
				ar.touch()
			}
			if d.Reasoning != "" {
				e.Emit("run.delta", map[string]any{"run": ar.Info.ID, "agent": agent, "kind": "thinking", "text": d.Reasoning})
			}
			if d.Content != "" {
				e.Emit("run.delta", map[string]any{"run": ar.Info.ID, "agent": agent, "kind": "content", "text": d.Content})
			}
		})
		if sem != nil {
			<-sem
		}
		// A reduced output ceiling is a length guess; when the guess is wrong the answer comes back
		// cut (finish_reason "length") or a tool call is severed outright (ErrTruncated). The cap,
		// not the model, failed — regenerate once at the endpoint's full cap instead of showing the
		// user half an answer or failing the run. The UI sees a stream break between the cut and the
		// complete answer; history keeps only the complete one. A call made without a ceiling never
		// retries this way: its cap is the endpoint's own, so regenerating would cut at the same byte.
		if req.MaxTokens > 0 && !uncapped {
			if err == nil && resp.FinishReason == "length" {
				uncapped = true
				e.Emit("run.delta", map[string]any{"run": ar.Info.ID, "agent": agent, "kind": "break"})
				attempt-- // retry without burning an attempt
				continue
			}
			if errors.Is(err, llm.ErrTruncated) {
				uncapped = true
				e.Emit("run.delta", map[string]any{"run": ar.Info.ID, "agent": agent, "kind": "break"})
				attempt--
				continue
			}
		}
		if err == nil {
			if resp.Usage.Prompt > 0 && est > 0 {
				r := float64(resp.Usage.Prompt) / float64(est)
				if r > 0.4 && r < 2.5 {
					*calib = 0.6**calib + 0.4*r
				}
			}
			e.Emit("run.delta", map[string]any{"run": ar.Info.ID, "agent": agent, "kind": "break"})
			return resp, nil
		}
		lastErr = err
		if errors.Is(err, llm.ErrContextLength) && onOverflow != nil && !overflowed {
			overflowed = true
			onOverflow()
			attempt-- // retry without burning an attempt
			continue
		}
		if ctx.Err() != nil || errors.Is(err, llm.ErrNoModel) {
			return nil, err
		}
		var ae *llm.APIError
		if errors.As(err, &ae) && ae.Status >= 400 && ae.Status < 500 && ae.Status != 429 {
			return nil, err
		}
	}
	return nil, lastErr
}

// sanitizeToolPairs guarantees every assistant tool_call has a matching tool
// message and vice versa — providers reject dangling pairs, which can appear
// after interruption or compaction.
func sanitizeToolPairs(msgs *[]llm.Message) {
	in := *msgs
	byID := map[string]llm.Message{}
	for _, m := range in {
		if m.Role == "tool" {
			byID[m.ToolCallID] = m
		}
	}
	out := make([]llm.Message, 0, len(in))
	for _, m := range in {
		switch {
		case m.Role == "tool":
			continue // re-emitted right after their assistant message; orphans are dropped
		case m.Role == "assistant" && len(m.ToolCalls) > 0:
			out = append(out, m)
			for _, tc := range m.ToolCalls {
				if r, ok := byID[tc.ID]; ok {
					out = append(out, r)
				} else {
					out = append(out, llm.Message{Role: "tool", ToolCallID: tc.ID, Name: tc.Name, Content: "Skipped: interrupted before this tool ran."})
				}
			}
		default:
			out = append(out, m)
		}
	}
	*msgs = out
}
