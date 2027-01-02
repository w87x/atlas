package llm

import "atlas/internal/redact"

// cloudKind: providers whose servers are not the user's own. A prompt carries the whole working context — memory, tool results, files read — and
// a key, token or password that happens to be in it must not travel to a third party (nor be stored in its logs).
func cloudKind(kind string) bool {
	switch kind {
	case "openai", "gemini", "grok", "openrouter":
		return true
	}
	return false
}

// redactMessages returns the messages with every credential in their text replaced; the originals are left alone.
func redactMessages(ms []Message) []Message {
	out := make([]Message, len(ms))
	for i, m := range ms {
		if clean, found := redact.Secrets(m.Content); len(found) > 0 {
			m.Content = clean
		}
		// tool-call arguments are egress too: a result carried a key in (redacted above), and the model's
		// echo of it — a command line, a file body — would otherwise ride back out unredacted. The slice is
		// shared with the caller's message, so it is cloned before the first write.
		cloned := false
		for j := range m.ToolCalls {
			clean, found := redact.Secrets(m.ToolCalls[j].Arguments)
			if len(found) == 0 {
				continue
			}
			if !cloned {
				m.ToolCalls = append([]ToolCall(nil), m.ToolCalls...)
				cloned = true
			}
			m.ToolCalls[j].Arguments = clean
		}
		out[i] = m
	}
	return out
}
