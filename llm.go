package main

// Minimal OpenAI-compatible chat completions client with tool calling and
// streaming. Works with OpenAI, OpenRouter, local servers (Ollama, LM Studio),
// etc. Configure via $XDG_CONFIG_HOME/do/config.json as a list of presets
// (base_url, api_key, model, name).
// The active preset persists to the XDG state home and is restored on launch;
// the TUI cycles presets with Opt+←/→.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type Message struct {
	Role       string     `json:"role"`
	Content    string     `json:"content,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	// Reasoning/reasoning_content carry the model's chain-of-thought. They are
	// display-only for most providers, but DeepSeek/Kimi thinking-mode models
	// reject a replayed conversation (400) unless the assistant's reasoning is
	// sent back verbatim once a tool call has occurred, so they're persisted
	// and round-tripped. reasoning_content is DeepSeek's field; reasoning is
	// OpenRouter's. Kept separate to replay each under its original name.
	Reasoning        string `json:"reasoning,omitempty"`
	ReasoningContent string `json:"reasoning_content,omitempty"`
}

type ToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type Usage struct {
	PromptTokens     int     `json:"prompt_tokens"`
	CompletionTokens int     `json:"completion_tokens"`
	TotalTokens      int     `json:"total_tokens"`
	Cost             float64 `json:"cost,omitempty"` // USD, when the provider reports it (e.g. OpenRouter)
}

// addUsage sums b into a (nil-safe) and returns the accumulator. Used to
// build session-wide token and cost totals from per-request usage.
func addUsage(a, b *Usage) *Usage {
	if b == nil {
		return a
	}
	if a == nil {
		a = &Usage{}
	}
	a.PromptTokens += b.PromptTokens
	a.CompletionTokens += b.CompletionTokens
	a.TotalTokens += b.TotalTokens
	a.Cost += b.Cost
	return a
}

// ZenUsageWindow is one quota window from the OpenCode Zen usage endpoint
// (GET {base}/usage): percent consumed and when it resets.
type ZenUsageWindow struct {
	Status   string `json:"status"`
	Percent  int    `json:"percent"`
	ResetsAt string `json:"resetsAt"`
}

// ZenUsage mirrors GET {base}/usage → {"usage": {rolling, weekly, monthly}}.
type ZenUsage struct {
	Rolling ZenUsageWindow `json:"rolling"`
	Weekly  ZenUsageWindow `json:"weekly"`
	Monthly ZenUsageWindow `json:"monthly"`
}

// IsZenGo reports whether the active preset points at an OpenCode Zen
// endpoint (base_url containing opencode.ai/zen), which serves /usage.
func (c *LLMClient) IsZenGo() bool {
	return strings.Contains(c.BaseURL, "opencode.ai/zen")
}

// Label renders quota for the status bar: rolling/weekly/monthly percent
// consumed, e.g. "go 2/52/26%".
func (z *ZenUsage) Label() string {
	return fmt.Sprintf("go %d/%d/%d%%", z.Rolling.Percent, z.Weekly.Percent, z.Monthly.Percent)
}

// zenHTTP is the short-timeout client for the Zen usage fetch: quota is
// status-bar garnish, not worth hanging a turn over.
var zenHTTP = &http.Client{Timeout: 20 * time.Second}

// fetchZenUsage GETs {baseURL}/usage with the preset API key. baseURL and
// key are passed by value so the fetch goroutine never races preset cycling
// mutating the client. Any failure is an error; the caller stays silent.
func fetchZenUsage(baseURL, apiKey string) (*ZenUsage, error) {
	req, err := http.NewRequest("GET", strings.TrimSuffix(baseURL, "/")+"/usage", nil)
	if err != nil {
		return nil, err
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	resp, err := zenHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		raw, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("zen usage failed (%d): %s", resp.StatusCode, string(raw))
	}
	var out struct {
		Usage ZenUsage `json:"usage"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return &out.Usage, nil
}

type completionRequest struct {
	Model         string    `json:"model"`
	Messages      []Message `json:"messages"`
	Tools         []Tool    `json:"tools,omitempty"`
	Stream        bool      `json:"stream"`
	StreamOptions struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
}

// Responses API wire types. The Responses API (POST /responses) speaks
// items/events rather than a messages array; these structs marshal into that
// shape and parse the streamed events back out, keeping the protocol fully
// contained in this file.

// responsesRequest is the /responses streaming request body.
type responsesRequest struct {
	Model        string `json:"model"`
	Instructions string `json:"instructions,omitempty"`
	Input        []any  `json:"input,omitempty"`
	Tools        []any  `json:"tools,omitempty"`
	Stream       bool   `json:"stream"`
}

// responsesTool is a function tool as the Responses API expects it: the name
// lives at the top level of the tool object (chat completions nests it inside
// "function").
type responsesTool struct {
	Type        string         `json:"type"`
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

// responsesToolCall is one of the assistant's tool calls as a top-level input
// item ("function_call"), matching the shape the API emits and re-accepts on
// the next request. call_id is the raw stored id — the pair key that
// function_call_output items reference; the item id is synthesized to an
// "fc_"-prefixed value only because the API rejects other prefixes there.
type responsesToolCall struct {
	Type      string `json:"type"` // "function_call"
	ID        string `json:"id"`
	CallID    string `json:"call_id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// responsesToolOutput is a tool result item ("function_call_output").
type responsesToolOutput struct {
	Type   string `json:"type"` // "function_call_output"
	CallID string `json:"call_id"`
	Output string `json:"output"`
}

// responsesInputMessage is a plain user/assistant message item. The API
// re-accepts prior assistant output as a message whose content items are
// "output_text"; user input uses "input_text". Both carry text the same way.
type responsesInputMessage struct {
	Type    string `json:"type"` // "message"
	Role    string `json:"role"` // "user" | "assistant"
	Content []struct {
		Type string `json:"type"` // "input_text" | "output_text"
		Text string `json:"text"`
	} `json:"content"`
}

// responsesUsage is the usage object in the response.completed event. The
// Responses API names its fields input/output rather than prompt/completion,
// so it maps onto the canonical Usage (below) instead of being used directly.
type responsesUsage struct {
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
	TotalTokens  int `json:"total_tokens"`
}

// respStreamEvent is one SSE data payload from a streaming /responses
// request. Only the fields and event types do cares about are present.
type respStreamEvent struct {
	Type        string          `json:"type"`
	Usage       *responsesUsage `json:"usage,omitempty"`
	Delta       string          `json:"delta,omitempty"`
	OutputIndex int             `json:"output_index"`
	Item        struct {
		ID        string `json:"id"`
		Type      string `json:"type"` // "function_call" | "message" | ...
		Name      string `json:"name"`
		CallID    string `json:"call_id"`
		Arguments string `json:"arguments"`
	} `json:"item"`
}

// streamChunk is one SSE data payload from a streaming completion.
type streamChunk struct {
	Choices []struct {
		Delta struct {
			Role             string `json:"role"`
			Content          string `json:"content"`
			Reasoning        string `json:"reasoning"`
			ReasoningContent string `json:"reasoning_content"`
			ToolCalls        []struct {
				Index    int    `json:"index"`
				ID       string `json:"id,omitempty"`
				Type     string `json:"type,omitempty"`
				Function struct {
					Name      string `json:"name,omitempty"`
					Arguments string `json:"arguments,omitempty"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage *Usage `json:"usage,omitempty"`
}

type LLMClient struct {
	BaseURL string
	APIKey  string
	Model   string
	// Protocol selects the wire API: "chat" (OpenAI chat completions, the
	// default) or "responses" (OpenAI Responses API).
	Protocol string
	// SessionID is stable for the persisted conversation and is sent to
	// providers that use it for routing and prompt caching.
	SessionID string
	HTTP      *http.Client
	presets   []Preset // all configured presets (cycling rotates through these)
	active    int      // index of the active preset
}

// Preset is one provider/model entry from the config file: an optional name
// (shown when cycling), an OpenAI-compatible base URL, an API key, the model
// to use, and an optional API protocol ("chat" or "responses"; defaults to
// "chat"). base_url and model are required (api_key may be empty for keyless
// local servers).
type Preset struct {
	Name     string `json:"name"`
	BaseURL  string `json:"base_url"`
	APIKey   string `json:"api_key"`
	Model    string `json:"model"`
	Protocol string `json:"api,omitempty"`
}

// config is the model configuration read from the XDG config home: a list of
// presets.
type config struct {
	Presets []Preset `json:"presets"`
}

// configDir returns the do config directory under the XDG config home,
// honoring $XDG_CONFIG_HOME and falling back to ~/.config per the XDG spec.
func configDir() string {
	dir := os.Getenv("XDG_CONFIG_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			home = "."
		}
		dir = filepath.Join(home, ".config")
	}
	return filepath.Join(dir, "do")
}

// configPath returns the path to the model config file.
func configPath() string {
	return filepath.Join(configDir(), "config.json")
}

// loadPresets reads the model presets from the XDG config home. Values may
// contain ${VAR} references, which are expanded from the environment so API
// keys can stay out of the file. A config file is required: missing,
// malformed, or unusable (no base_url + model) configs print an error and
// exit — fail fast at launch.
func loadPresets() []Preset {
	path := configPath()
	var cfg config
	data, err := os.ReadFile(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: no config file at %s — create one (see README.md)\n", path)
		os.Exit(1)
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		fmt.Fprintf(os.Stderr, "error: bad config file at %s: %s\n", path, err)
		os.Exit(1)
	}

	var presets []Preset
	for _, p := range cfg.Presets {
		p.Name = os.ExpandEnv(p.Name)
		p.BaseURL = os.ExpandEnv(p.BaseURL)
		p.APIKey = os.ExpandEnv(p.APIKey)
		p.Model = os.ExpandEnv(p.Model)
		p.Protocol = os.ExpandEnv(p.Protocol)
		if p.BaseURL == "" || p.Model == "" {
			continue // skip presets missing base_url or model
		}
		presets = append(presets, p)
	}
	if len(presets) == 0 {
		fmt.Fprintf(os.Stderr, "error: no usable presets in %s — each needs a base_url and a model\n", path)
		os.Exit(1)
	}
	return presets
}

// activePresetPath is where the name of the active preset is persisted, in the
// XDG state home, so the choice survives restarts.
func activePresetPath() string {
	return filepath.Join(stateDir(), "active-preset")
}

// saveActivePreset persists the active preset's model (best-effort). The model
// is used rather than the display name because multiple presets may share a
// name (for example, several models from the same provider).
func saveActivePreset(p Preset) {
	value := p.Model
	if value == "" {
		value = p.Name
	}
	if value == "" {
		return
	}
	os.MkdirAll(stateDir(), 0o755)
	os.WriteFile(activePresetPath(), []byte(value), 0o644)
}

// loadActivePreset returns the persisted active preset model (or legacy name),
// if any.
func loadActivePreset() string {
	data, err := os.ReadFile(activePresetPath())
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

// newLLMClient builds a client from the config file presets, selecting the
// persisted active preset (else the first one). A config file is required —
// loadPresets exits when it's missing or unusable.
func newLLMClient() *LLMClient {
	c := &LLMClient{HTTP: &http.Client{Timeout: 5 * time.Minute}}

	c.presets = loadPresets()
	active := loadActivePreset()
	for i, p := range c.presets {
		// Match the model first. This handles duplicate preset names;
		// matching the name remains compatible with older state files.
		if (p.Model != "" && p.Model == active) || (p.Model == "" && p.Name == active) {
			c.active = i
			break
		}
	}
	c.applyPreset()
	return c
}

// applyPreset copies the active preset's fields onto the client.
func (c *LLMClient) applyPreset() {
	if len(c.presets) == 0 {
		return
	}
	p := c.presets[c.active]
	c.BaseURL = p.BaseURL
	c.APIKey = p.APIKey
	c.Model = p.Model
	c.Protocol = p.Protocol
	if c.Protocol == "" {
		c.Protocol = "chat"
	}
}

// cyclePreset rotates the active preset by delta (+1 forward, -1 backward),
// applies it, and persists the choice. No-op with fewer than two presets.
func (c *LLMClient) cyclePreset(delta int) {
	if len(c.presets) < 2 {
		return
	}
	c.active = (c.active + delta + len(c.presets)) % len(c.presets)
	c.applyPreset()
	saveActivePreset(c.presets[c.active])
}

// activePresetName returns the active preset's name ("" when unnamed).
func (c *LLMClient) activePresetName() string {
	if len(c.presets) == 0 || c.presets[c.active].Name == "" {
		return ""
	}
	return c.presets[c.active].Name
}

// ModelLabel renders the model for the status bar, e.g. "glm-5.2 (z.ai)" when
// the preset has a name, or just the bare model otherwise.
func (c *LLMClient) ModelLabel() string {
	if name := c.activePresetName(); name != "" && name != c.Model {
		return c.Model + " (" + name + ")"
	}
	return c.Model
}

// CompleteStream sends the conversation as a streaming request with tool
// definitions and returns the fully assembled assistant message (content +
// tool calls) and token usage. onReasoning is called with each
// reasoning/reasoning_content delta as it arrives (may be nil). Content is
// accumulated silently and returned at the end — only reasoning tokens are
// surfaced mid-stream, for the thinking marquee.
func (c *LLMClient) CompleteStream(ctx context.Context, messages []Message, onReasoning func(string)) (Message, *Usage, error) {
	return c.complete(ctx, messages, tools(), onReasoning)
}

// CompletePlain is CompleteStream without tool definitions, so the model
// can't call tools — used for one-off prompts like /compact summaries.
func (c *LLMClient) CompletePlain(ctx context.Context, messages []Message, onReasoning func(string)) (Message, *Usage, error) {
	return c.complete(ctx, messages, nil, onReasoning)
}

func (c *LLMClient) complete(ctx context.Context, messages []Message, tools []Tool, onReasoning func(string)) (Message, *Usage, error) {
	switch c.Protocol {
	case "responses":
		return c.completeResponses(ctx, messages, tools, onReasoning)
	default: // "chat" and any unknown value
		return c.completeChat(ctx, messages, tools, onReasoning)
	}
}

// doRequest posts body to baseURL+path with the shared headers every provider
// expects: API key, JSON body, SSE streaming, client attribution, and the
// OpenCode Go session header. Returns the response (caller drains/closes it).
func (c *LLMClient) doRequest(ctx context.Context, path string, body []byte) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, "POST", c.BaseURL+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	if c.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
	// App attribution headers (used by OpenRouter, ignored elsewhere).
	req.Header.Set("HTTP-Referer", "https://github.com/xanderstrike/do")
	req.Header.Set("X-OpenRouter-Title", "do")
	// OpenCode Go uses these to identify the client and keep routing/cache
	// affinity across requests in one conversation.
	req.Header.Set("User-Agent", "do/"+version)
	if c.SessionID != "" {
		req.Header.Set("x-opencode-session", c.SessionID)
	}
	return c.HTTP.Do(req)
}

func (c *LLMClient) completeChat(ctx context.Context, messages []Message, tools []Tool, onReasoning func(string)) (Message, *Usage, error) {
	body, err := json.Marshal(completionRequest{
		Model:    c.Model,
		Messages: messages,
		Tools:    tools,
		Stream:   true,
		StreamOptions: struct {
			IncludeUsage bool `json:"include_usage"`
		}{IncludeUsage: true},
	})
	if err != nil {
		return Message{}, nil, err
	}

	resp, err := c.doRequest(ctx, "/chat/completions", body)
	if err != nil {
		return Message{}, nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		raw, _ := io.ReadAll(resp.Body)
		return Message{}, nil, fmt.Errorf("LLM request failed (%d): %s", resp.StatusCode, string(raw))
	}

	var msg Message
	var usage *Usage
	toolCallsByIndex := map[int]*ToolCall{}
	var order []int

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 1024*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data:") {
			continue // blank lines, keep-alive comments, event tags
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			break
		}
		var chunk streamChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			continue // skip malformed chunks
		}
		if chunk.Usage != nil {
			usage = chunk.Usage
		}
		for _, choice := range chunk.Choices {
			d := choice.Delta
			// Accumulate reasoning so it can be replayed (see Message); it's
			// also streamed to onReasoning for the thinking marquee.
			if d.Reasoning != "" {
				msg.Reasoning += d.Reasoning
				if onReasoning != nil {
					onReasoning(d.Reasoning)
				}
			}
			if d.ReasoningContent != "" {
				msg.ReasoningContent += d.ReasoningContent
				if onReasoning != nil {
					onReasoning(d.ReasoningContent)
				}
			}
			if d.Role != "" {
				msg.Role = d.Role
			}
			if d.Content != "" {
				msg.Content += d.Content
			}
			for _, tc := range d.ToolCalls {
				existing, ok := toolCallsByIndex[tc.Index]
				if !ok {
					existing = &ToolCall{Type: "function"}
					toolCallsByIndex[tc.Index] = existing
					order = append(order, tc.Index)
				}
				if tc.ID != "" {
					existing.ID = tc.ID
				}
				if tc.Function.Name != "" {
					existing.Function.Name = tc.Function.Name
				}
				if tc.Function.Arguments != "" {
					existing.Function.Arguments += tc.Function.Arguments
				}
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return Message{}, nil, err
	}

	if msg.Role == "" {
		msg.Role = "assistant"
	}
	for _, idx := range order {
		msg.ToolCalls = append(msg.ToolCalls, *toolCallsByIndex[idx])
	}
	return msg, usage, nil
}

// splitSystem splits the leading system message (do's canonical conversation
// always starts with one) from the rest. Returns (system, others).
func splitSystem(messages []Message) (string, []Message) {
	if len(messages) > 0 && messages[0].Role == "system" {
		return messages[0].Content, messages[1:]
	}
	return "", messages
}

// responsesCallID maps a stored tool-call id to the id of a function_call
// input item: the API requires those to start with "fc_". The call_id (which
// pairs a function_call with its function_call_output) is always the raw
// stored id. Deterministic, so the same call maps to the same wire id.
func responsesCallID(stored string) string {
	if strings.HasPrefix(stored, "fc_") {
		return stored
	}
	return "fc_" + stored
}

// responsesInput converts canonical messages to Responses API input items,
// in order. System messages are skipped (handled via the instructions field);
// assistant tool calls become top-level function_call items; tool results
// become function_call_output items; everything else is a plain message item.
func responsesInput(messages []Message) []any {
	var items []any
	for _, m := range messages {
		switch m.Role {
		case "user":
			items = append(items, responsesInputMessage{
				Type: "message",
				Role: "user",
				Content: []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				}{{Type: "input_text", Text: m.Content}},
			})
		case "assistant":
			if m.Content != "" {
				items = append(items, responsesInputMessage{
					Type: "message",
					Role: "assistant",
					Content: []struct {
						Type string `json:"type"`
						Text string `json:"text"`
					}{{Type: "output_text", Text: m.Content}},
				})
			}
			for _, tc := range m.ToolCalls {
				items = append(items, responsesToolCall{
					Type:      "function_call",
					ID:        responsesCallID(tc.ID),
					CallID:    tc.ID, // raw call id; the pairing key for outputs
					Name:      tc.Function.Name,
					Arguments: tc.Function.Arguments,
				})
			}
		case "tool":
			items = append(items, responsesToolOutput{
				Type:   "function_call_output",
				CallID: m.ToolCallID, // must match the raw call id of the function_call
				Output: m.Content,
			})
		}
	}
	return items
}

// responsesTools converts canonical tools() output to the Responses API shape
// (name at the top level of the tool object).
func responsesTools(tools []Tool) []any {
	out := make([]any, 0, len(tools))
	for _, t := range tools {
		out = append(out, responsesTool{
			Type:        t.Type,
			Name:        t.Function.Name,
			Description: t.Function.Description,
			Parameters:  t.Function.Parameters,
		})
	}
	return out
}

// completeResponses drives the OpenAI Responses API (/responses) with tool
// calling and streaming: a single-turn request whose events are parsed into
// the same canonical Message/Usage contract completeChat produces. The system
// message is sent as instructions; input items carry the rest of the
// conversation. Assistant text streams in response.output_text.delta events;
// tool calls are announced in response.output_item.added (name, call id), get
// their arguments via response.function_call_arguments.delta (keyed by the
// item's output index, since the delta events carry no id), and are finalized
// in response.output_item.done.
func (c *LLMClient) completeResponses(ctx context.Context, messages []Message, tools []Tool, onReasoning func(string)) (Message, *Usage, error) {
	system, rest := splitSystem(messages)

	body, err := json.Marshal(responsesRequest{
		Model:        c.Model,
		Instructions: system,
		Input:        responsesInput(rest),
		Tools:        responsesTools(tools),
		Stream:       true,
	})
	if err != nil {
		return Message{}, nil, err
	}

	resp, err := c.doRequest(ctx, "/responses", body)
	if err != nil {
		return Message{}, nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		raw, _ := io.ReadAll(resp.Body)
		return Message{}, nil, fmt.Errorf("LLM request failed (%d): %s", resp.StatusCode, string(raw))
	}

	var msg Message
	var usage *Usage
	callByIndex := map[int]*ToolCall{} // output index → half-assembled tool call
	var order []int                    // indices in stream order

	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 0, 1024*1024), 1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			break
		}
		var ev respStreamEvent
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			continue // skip malformed or unknown fields
		}
		switch ev.Type {
		case "response.output_text.delta":
			msg.Content += ev.Delta
		case "response.output_item.added":
			if ev.Item.Type == "function_call" && ev.Item.Name != "" {
				call := &ToolCall{Type: "function"}
				call.Function.Name = ev.Item.Name
				callByIndex[ev.OutputIndex] = call
				order = append(order, ev.OutputIndex)
			}
		case "response.function_call_arguments.delta":
			call := callByIndex[ev.OutputIndex]
			if call == nil {
				call = &ToolCall{Type: "function"}
				callByIndex[ev.OutputIndex] = call
			}
			call.Function.Arguments += ev.Delta
		case "response.output_item.done":
			if ev.Item.Type == "function_call" && ev.Item.Name != "" {
				call := callByIndex[ev.OutputIndex]
				if call == nil {
					call = &ToolCall{Type: "function"}
					callByIndex[ev.OutputIndex] = call
					order = append(order, ev.OutputIndex)
				}
				// ID is the raw call_id: runAgent uses it as the tool result's
				// ToolCallID, and the next request pairs output items by it.
				call.ID = ev.Item.CallID
				if call.ID == "" {
					call.ID = ev.Item.ID
				}
				call.Function.Name = ev.Item.Name
				if ev.Item.Arguments != "" {
					call.Function.Arguments = ev.Item.Arguments // full args, authoritative
				}
			}
		case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
			if onReasoning != nil && ev.Delta != "" {
				onReasoning(ev.Delta)
			}
		case "response.completed":
			if ev.Usage != nil {
				usage = &Usage{
					PromptTokens:     ev.Usage.InputTokens,
					CompletionTokens: ev.Usage.OutputTokens,
					TotalTokens:      ev.Usage.TotalTokens,
				}
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return Message{}, nil, err
	}

	if msg.Role == "" {
		msg.Role = "assistant"
	}
	// Tool calls in stream order. The dedupe guard handles parallel calls
	// (distinct indices) and the add→done sequence for a single call.
	seen := map[string]bool{}
	for _, idx := range order {
		call := callByIndex[idx]
		if call == nil || call.ID == "" || seen[call.ID] {
			continue
		}
		seen[call.ID] = true
		msg.ToolCalls = append(msg.ToolCalls, *call)
	}
	return msg, usage, nil
}
