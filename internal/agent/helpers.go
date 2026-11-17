package agent

import (
	"assistant/internal/llm"
)

// orNone renders an empty value as "(none)" instead of showing nothing.
func orNone(s string) string {
	if s == "" {
		return "(none)"
	}
	return s
}

// llmDown reports whether no model can currently be reached (see llm.Router health);
// a nil router is down for every practical purpose.
func (e *Engine) llmDown() bool {
	if e.LLM == nil {
		return true
	}
	down, _, _ := e.LLM.Down()
	return down
}
func drain(ch <-chan string) []string {
	if ch == nil {
		return nil
	}
	var out []string
	for {
		select {
		case s := <-ch:
			out = append(out, s)
		default:
			return out
		}
	}
}

func drainPeek(ch chan string) bool { return ch != nil && len(ch) > 0 }

func llmMsg(role, content string) llm.Message { return llm.Message{Role: role, Content: content} }
