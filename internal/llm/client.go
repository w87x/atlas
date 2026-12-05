package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strconv"
	"strings"
	"time"
)

// Client is a stateless OpenAI-compatible HTTP client.
type Client struct {
	HTTP *http.Client
	// IdleTimeout aborts a stream that goes silent (0 → 10 minutes). Local servers can be quiet for a long
	// time while they process a big prompt, so it is generous; it only exists so a hung server cannot hold a
	// model slot forever.
	IdleTimeout time.Duration
}

// ErrTruncated means the reply was cut off (dropped stream, or the output limit hit in the middle of tool calls).
var ErrTruncated = errors.New("llm: reply was cut off")

func NewClient() *Client {
	return &Client{HTTP: &http.Client{Transport: &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		ResponseHeaderTimeout: 10 * time.Minute, // local models may need to load first
		MaxIdleConnsPerHost:   8,
		IdleConnTimeout:       90 * time.Second,
	}}}
}

type wireMessage struct {
	Role       string         `json:"role"`
	Content    any            `json:"content"`
	ToolCalls  []wireToolCall `json:"tool_calls,omitempty"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
	Name       string         `json:"name,omitempty"`
}
type wireToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

func hasImageData(ims []Image) bool {
	for _, im := range ims {
		if len(im.Data) > 0 {
			return true
		}
	}
	return false
}

func toWire(ms []Message) []wireMessage {
	out := make([]wireMessage, 0, len(ms))
	for _, m := range ms {
		w := wireMessage{Role: m.Role, ToolCallID: m.ToolCallID, Name: m.Name}
		switch {
		case hasImageData(m.Images):
			// OpenAI-style multimodal content: text first, then each image as a data URL
			parts := make([]map[string]any, 0, len(m.Images)+1)
			if m.Content != "" {
				parts = append(parts, map[string]any{"type": "text", "text": m.Content})
			}
			for _, im := range m.Images {
				if len(im.Data) == 0 {
					continue
				}
				parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]any{
					"url": "data:" + im.MIME + ";base64," + base64.StdEncoding.EncodeToString(im.Data)}})
			}
			w.Content = parts
		case m.Content == "" && len(m.ToolCalls) > 0:
			w.Content = nil
		default:
			w.Content = m.Content
		}
		for _, tc := range m.ToolCalls {
			var c wireToolCall
			c.ID, c.Type = tc.ID, "function"
			c.Function.Name = tc.Name
			c.Function.Arguments = tc.Arguments
			if c.Function.Arguments == "" {
				c.Function.Arguments = "{}"
			}
			w.ToolCalls = append(w.ToolCalls, c)
		}
		out = append(out, w)
	}
	return out
}

func (c *Client) newReq(ctx context.Context, ep Endpoint, path string, body any) (*http.Request, error) {
	b, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(ep.BaseURL, "/")+path, bytes.NewReader(b))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if ep.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+ep.APIKey)
	}
	return req, nil
}

func apiError(resp *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
	e := &APIError{Status: resp.StatusCode, Body: string(b)}
	if ra := resp.Header.Get("Retry-After"); ra != "" {
		if n, err := strconv.Atoi(ra); err == nil {
			e.RetryAfter = time.Duration(n) * time.Second
		}
	}
	return e
}

// textOf coerces a streamed delta field to plain text. The common case is a JSON string, but some
// servers' reasoning formats put an object or array there instead (seen in practice with some local
// reasoning models) — decoding straight into a Go string would fail the type check and, since this field
// lives inside the same chunk as ordinary content and tool calls, silently drop the entire chunk over it,
// not just the reasoning. Coercion never fails: a non-string value falls back to its raw JSON text rather
// than vanishing outright.
func textOf(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	return string(raw)
}

func isContextErr(e *APIError) bool {
	l := strings.ToLower(e.Body)
	return e.Status == 400 && (strings.Contains(l, "context length") || strings.Contains(l, "context_length") ||
		strings.Contains(l, "maximum context") || strings.Contains(l, "too many tokens") ||
		strings.Contains(l, "exceeds the context") || strings.Contains(l, "context window"))
}

// Chat performs one streaming completion against ep. onDelta may be nil.
func (c *Client) Chat(ctx context.Context, ep Endpoint, r Request, onDelta func(Delta)) (*Response, error) {
	if cloudKind(ep.Kind) { // what goes to a company's servers carries no credentials
		r.Messages = redactMessages(r.Messages)
	}
	body := map[string]any{
		"model":    ep.Model,
		"messages": toWire(r.Messages),
		"stream":   true,
		// ask for usage in the final chunk; servers that don't know it ignore it
		"stream_options": map[string]any{"include_usage": true},
	}
	if r.NoThinking && ep.Kind == "lmstudio" && strings.Contains(strings.ToLower(ep.Model), "qwen3.5") {
		body["chat_template_kwargs"] = map[string]any{"enable_thinking": false}
	}
	// Tools are always sent when a request carries them. The discovered "supports tools"
	// capability is informational only: honoring it here once silently stripped the schema
	// from every request for models whose server did not advertise the capability — the
	// model then truthfully answered that no tools were registered, narrated "making tool
	// calls" and stalled, and nothing on the atlas side ever said why. A server that truly
	// rejects the field says so with an error, and the retry below drops it for that call.
	if len(r.Tools) > 0 {
		tools := make([]map[string]any, 0, len(r.Tools))
		for _, t := range r.Tools {
			params := t.Parameters
			if len(params) == 0 {
				params = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			tools = append(tools, map[string]any{"type": "function", "function": map[string]any{
				"name": t.Name, "description": t.Description, "parameters": params}})
		}
		body["tools"] = tools
	}
	switch {
	case r.Temperature != nil:
		body["temperature"] = *r.Temperature
	case ep.Temp != nil:
		body["temperature"] = *ep.Temp
	}
	if mt := r.MaxTokens; mt > 0 {
		if ep.MaxOut > 0 && ep.MaxOut < mt {
			mt = ep.MaxOut
		}
		body["max_tokens"] = mt
	} else if ep.MaxOut > 0 {
		body["max_tokens"] = ep.MaxOut
	}
	if r.ReasoningEffort != "" {
		body["reasoning_effort"] = r.ReasoningEffort
	}
	// JSON mode: LM Studio only accepts json_schema/text, so it relies on the prompt (+ ExtractJSON);
	// other providers get json_object, retried without it if a compatible-but-picky server rejects it.
	if r.JSON && ep.Kind != "lmstudio" {
		body["response_format"] = map[string]any{"type": "json_object"}
	}
	idle := c.IdleTimeout
	if idle <= 0 {
		idle = 10 * time.Minute
	}
	rctx, cancelReq := context.WithCancel(ctx)
	defer cancelReq()
	stalled := false
	watchdog := time.AfterFunc(idle, func() { stalled = true; cancelReq() })
	defer watchdog.Stop()
	do := func() (*http.Response, error) {
		req, err := c.newReq(rctx, ep, "/chat/completions", body)
		if err != nil {
			return nil, err
		}
		return c.HTTP.Do(req)
	}
	resp, err := do()
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == 400 && body["response_format"] != nil {
		ae := apiError(resp).(*APIError)
		if strings.Contains(ae.Body, "response_format") {
			delete(body, "response_format")
			resp.Body.Close()
			if resp, err = do(); err != nil {
				return nil, err
			}
			defer resp.Body.Close()
		} else {
			return nil, ae
		}
	}
	// Tools are sent unconditionally (see above); a server that genuinely rejects the field
	// gets one retry without it, so a hard "no tools here" server still answers.
	if resp.StatusCode == 400 && body["tools"] != nil {
		ae := apiError(resp).(*APIError)
		if strings.Contains(ae.Body, "tool") {
			delete(body, "tools")
			resp.Body.Close()
			if resp, err = do(); err != nil {
				return nil, err
			}
			defer resp.Body.Close()
		} else {
			return nil, ae
		}
	}
	if resp.StatusCode/100 != 2 {
		ae := apiError(resp).(*APIError)
		if isContextErr(ae) {
			return nil, fmt.Errorf("%w: %s", ErrContextLength, ae.Body)
		}
		return nil, ae
	}
	out := &Response{Model: ep.Model}
	ts := &thinkSplitter{}
	emit := func(content, reasoning string) {
		if reasoning != "" {
			out.Reasoning += reasoning
		}
		if content != "" {
			out.Content += content
		}
		if onDelta != nil && (content != "" || reasoning != "") {
			onDelta(Delta{Content: content, Reasoning: reasoning})
		}
	}
	calls := map[int]*ToolCall{}
	var order []int
	addCall := func(idx int, id, name, args string) {
		tc, ok := calls[idx]
		if !ok {
			tc = &ToolCall{}
			calls[idx] = tc
			order = append(order, idx)
		}
		if id != "" {
			tc.ID = id
		}
		if name != "" {
			tc.Name += name
		}
		tc.Arguments += args
	}

	type chunk struct {
		Model   string `json:"model"`
		Choices []struct {
			Delta struct {
				Content          json.RawMessage `json:"content"`
				ReasoningContent json.RawMessage `json:"reasoning_content"`
				Reasoning        json.RawMessage `json:"reasoning"`
				ToolCalls        []struct {
					Index    *int   `json:"index"`
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"delta"`
			Message *struct {
				Content   json.RawMessage `json:"content"`
				Reasoning json.RawMessage `json:"reasoning_content"`
				ToolCalls []struct {
					ID       string `json:"id"`
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage *struct {
			PromptTokens     int `json:"prompt_tokens"`
			CompletionTokens int `json:"completion_tokens"`
			PromptDetails    *struct {
				CachedTokens int `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
		} `json:"usage"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	loggedBadChunk := false
	handle := func(data []byte) error {
		var ch chunk
		if err := json.Unmarshal(data, &ch); err != nil {
			// Every line reaching here already passed the SSE "data:" prefix filter, so this is a genuine
			// decode failure, not a keep-alive — log it once per stream (not every line) so a server sending
			// a shape this struct can't parse at all is at least diagnosable, instead of silently vanishing
			// exactly like the reasoning-field bug this same fix addresses below.
			if !loggedBadChunk {
				loggedBadChunk = true
				log.Printf("llm: stream chunk did not parse, dropping it (further ones this stream stay silent): %v", err)
			}
			return nil
		}
		if ch.Error != nil && ch.Error.Message != "" {
			return fmt.Errorf("llm: stream error: %s", ch.Error.Message)
		}
		if ch.Usage != nil {
			cached := 0
			if ch.Usage.PromptDetails != nil {
				cached = ch.Usage.PromptDetails.CachedTokens
			}
			out.Usage = Usage{Prompt: ch.Usage.PromptTokens, Completion: ch.Usage.CompletionTokens, Cached: cached}
		}
		for _, choice := range ch.Choices {
			d := choice.Delta
			if rs := textOf(d.ReasoningContent) + textOf(d.Reasoning); rs != "" {
				emit("", rs)
			}
			if content := textOf(d.Content); content != "" {
				emit(ts.feed(content))
			}
			for i, tc := range d.ToolCalls {
				idx := i
				if tc.Index != nil {
					idx = *tc.Index
				}
				addCall(idx, tc.ID, tc.Function.Name, tc.Function.Arguments)
			}
			if m := choice.Message; m != nil { // non-streaming fallback
				if r := textOf(m.Reasoning); r != "" {
					emit("", r)
				}
				if content := textOf(m.Content); content != "" {
					emit(ts.feed(content))
				}
				for i, tc := range m.ToolCalls {
					addCall(i, tc.ID, tc.Function.Name, tc.Function.Arguments)
				}
			}
			if choice.FinishReason != "" {
				out.FinishReason = choice.FinishReason
			}
		}
		return nil
	}

	if !strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream") {
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			return nil, err
		}
		if err := handle(b); err != nil {
			return nil, err
		}
	} else {
		rd := bufio.NewReaderSize(resp.Body, 64<<10)
		done := false
		for {
			line, err := rd.ReadString('\n')
			watchdog.Reset(idle)
			line = strings.TrimSpace(line)
			if strings.HasPrefix(line, "data:") {
				data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
				if data == "[DONE]" {
					done = true
					break
				}
				if herr := handle([]byte(data)); herr != nil {
					return nil, herr
				}
			}
			if err != nil {
				if stalled {
					return nil, fmt.Errorf("llm: no data from the model for %s (server stalled)", idle)
				}
				if err == io.EOF {
					if !done && out.FinishReason == "" {
						return nil, fmt.Errorf("%w: the stream ended before the model finished", ErrTruncated)
					}
					break
				}
				return nil, err
			}
		}
	}
	emit(ts.flush())
	for i, idx := range order {
		tc := calls[idx]
		if tc.ID == "" {
			tc.ID = fmt.Sprintf("call_%d_%d", time.Now().UnixNano()%1e9, i)
		}
		if strings.TrimSpace(tc.Arguments) == "" {
			tc.Arguments = "{}"
		}
		out.ToolCalls = append(out.ToolCalls, *tc)
	}
	if out.FinishReason == "length" && len(out.ToolCalls) > 0 {
		return nil, fmt.Errorf("%w: the output limit was hit in the middle of a tool call; raise “max output” for this model or ask for less", ErrTruncated)
	}
	if out.Usage.Prompt == 0 && out.Usage.Completion == 0 {
		out.Usage.Prompt = EstimateMessages(r.Messages) + EstimateTools(r.Tools)
		out.Usage.Completion = EstimateTokens(out.Content + out.Reasoning)
	}
	return out, nil
}

// DefaultTranscribeModel is the STT model sent when the endpoint carries no model of its own: "whisper-1" is
// the classic Whisper name every OpenAI-compatible /audio/transcriptions endpoint understands.
const DefaultTranscribeModel = "whisper-1"

// Transcribe turns audio bytes into text by posting them to an OpenAI-compatible /audio/transcriptions
// endpoint (Whisper and its siblings: OpenAI, Groq). A provider without the endpoint answers 404/405, which
// becomes an error that names the fix instead of a bare status line.
func (c *Client) Transcribe(ctx context.Context, ep Endpoint, audio []byte, filename, mime string) (string, error) {
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	model := ep.Model
	if model == "" {
		model = DefaultTranscribeModel
	}
	_ = mw.WriteField("model", model)
	if mime == "" {
		mime = "application/octet-stream"
	}
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", fmt.Sprintf("form-data; name=\"file\"; filename=\"%s\"", strings.NewReplacer("\"", "", "\\", "", "\r", " ", "\n", " ").Replace(filename)))
	h.Set("Content-Type", mime)
	fw, err := mw.CreatePart(h)
	if err != nil {
		return "", err
	}
	if _, err := fw.Write(audio); err != nil {
		return "", err
	}
	_ = mw.Close()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(ep.BaseURL, "/")+"/audio/transcriptions", &buf)
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if ep.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+ep.APIKey)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		ae := apiError(resp).(*APIError)
		if ae.Status == 404 || ae.Status == 405 { // the provider simply has no such endpoint
			return "", &APIError{Status: ae.Status, Body: "no /audio/transcriptions endpoint here, so this provider cannot turn audio into text — point the “Transcribe voice notes (STT)” action at one that can (OpenAI “whisper-1”, Groq “whisper-large-v3”)"}
		}
		return "", ae
	}
	var r struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return "", err
	}
	return strings.TrimSpace(r.Text), nil
}

// Transcribe runs speech-to-text for ref with the same key rotation and model fallback as Chat. Call sites
// resolve the "transcribe" action with ActionRef, so the user can point it at any provider that offers
// /audio/transcriptions. A provider that lacks the endpoint fails with the clear error from Client.Transcribe
// (which the Telegram bot relays to the user as a reply).
func (r *Router) Transcribe(ctx context.Context, ref string, audio []byte, filename, mime string) (string, error) {
	var out string
	err := r.each(ctx, ref, "chat", func(ep Endpoint, t target) error {
		text, err := r.client.Transcribe(ctx, ep, audio, filename, mime)
		if err != nil {
			return err
		}
		out = text
		return nil
	})
	return out, err
}

// Embed returns one vector per input.
func (c *Client) Embed(ctx context.Context, ep Endpoint, inputs []string) ([][]float32, error) {
	req, err := c.newReq(ctx, ep, "/embeddings", map[string]any{"model": ep.Model, "input": inputs})
	if err != nil {
		return nil, err
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return nil, apiError(resp)
	}
	var r struct {
		Data []struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return nil, err
	}
	out := make([][]float32, len(inputs))
	for _, d := range r.Data {
		if d.Index >= 0 && d.Index < len(out) {
			out[d.Index] = d.Embedding
		}
	}
	for i := range out {
		if out[i] == nil {
			return nil, fmt.Errorf("llm: embedding %d missing in response", i)
		}
	}
	return out, nil
}

// Discovered describes a model reported by a provider.
type Discovered struct {
	ID         string `json:"id"`
	Kind       string `json:"kind"`        // chat | embedding
	Context    int    `json:"context"`     // suggested window: the model's maximum
	MaxContext int    `json:"max_context"` // architectural maximum, if known
	Loaded     bool   `json:"loaded"`      // LM Studio: currently in memory
	Tools      bool   `json:"tools"`       // advertises tool calling (unknown → true)
	Vision     bool   `json:"vision"`
}

func hasCap(caps []string, want string) bool {
	for _, c := range caps {
		if c == want {
			return true
		}
	}
	return false
}

func looksLikeEmbedding(id string) bool {
	l := strings.ToLower(id)
	return strings.Contains(l, "embed") || strings.Contains(l, "bge-") || strings.Contains(l, "e5-") || strings.Contains(l, "minilm")
}

// realtimeOnly reports model ids that only speak a streaming/audio protocol (Gemini Live over WebSocket, text
// to speech), which fail every ordinary chat-completions call with HTTP 400.
func realtimeOnly(id string) bool {
	l := strings.ToLower(id)
	for _, p := range strings.FieldsFunc(l, func(r rune) bool { return r == '-' || r == '_' || r == '.' || r == '/' || r == ':' }) {
		if p == "live" || p == "tts" || p == "realtime" {
			return true
		}
	}
	return strings.Contains(l, "native-audio")
}

// ListModels queries GET /models. For LM Studio it enriches the result from
// its native /api/v0/models endpoint (type, load state, context, capabilities).
func (c *Client) ListModels(ctx context.Context, baseURL, apiKey string) ([]Discovered, error) {
	get := func(u string, out any) error {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return err
		}
		if apiKey != "" {
			req.Header.Set("Authorization", "Bearer "+apiKey)
		}
		resp, err := c.HTTP.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode/100 != 2 {
			return apiError(resp)
		}
		return json.NewDecoder(resp.Body).Decode(out)
	}
	base := strings.TrimRight(baseURL, "/")
	var native struct {
		Data []struct {
			ID           string   `json:"id"`
			Type         string   `json:"type"`
			State        string   `json:"state"`
			MaxCtx       int      `json:"max_context_length"`
			LoadedCtx    int      `json:"loaded_context_length"`
			Capabilities []string `json:"capabilities"`
		} `json:"data"`
	}
	if root := strings.TrimSuffix(base, "/v1"); root != base {
		if err := get(root+"/api/v0/models", &native); err == nil && len(native.Data) > 0 {
			var out []Discovered
			for _, m := range native.Data {
				d := Discovered{ID: m.ID, Kind: "chat", MaxContext: m.MaxCtx, Loaded: m.State == "loaded", Vision: m.Type == "vlm" || hasCap(m.Capabilities, "vision")}
				// use the model's full window; if the server actually loaded it smaller, the router
				// learns the real limit from the first overflow error (see Router.learnWindow)
				switch {
				case m.MaxCtx > 0:
					d.Context = m.MaxCtx
				case m.LoadedCtx > 0:
					d.Context = m.LoadedCtx
				}
				if m.Type == "embeddings" || looksLikeEmbedding(m.ID) {
					d.Kind = "embedding"
				}
				for _, cp := range m.Capabilities {
					if cp == "tool_use" {
						d.Tools = true
					}
				}
				d.Tools = d.Tools && d.Kind == "chat"
				out = append(out, d)
			}
			return out, nil
		}
	}
	var r struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := get(base+"/models", &r); err != nil {
		return nil, err
	}
	var out []Discovered
	for _, m := range r.Data {
		id := strings.TrimPrefix(m.ID, "models/")
		if realtimeOnly(id) {
			continue
		}
		d := Discovered{ID: id, Kind: "chat", Tools: true, Vision: true} // unknown → assume yes; the model list lets you turn it off
		if looksLikeEmbedding(id) {
			d.Kind, d.Tools, d.Vision = "embedding", false, false
		}
		out = append(out, d)
	}
	return out, nil
}
