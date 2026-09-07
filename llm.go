package main

// Minimal OpenAI-compatible chat completions client with tool calling and
// streaming. Works with OpenAI, OpenRouter, local servers (Ollama, LM Studio),
// etc. Configure via $XDG_CONFIG_HOME/do/config.json as a list of presets
// (base_url, api_key, model, name) or env: DO_BASE_URL, DO_API_KEY, DO_MODEL.
// Env wins over the active preset, which wins over the built-in defaults.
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

type completionRequest struct {
	Model         string    `json:"model"`
	Messages      []Message `json:"messages"`
	Tools         []Tool    `json:"tools,omitempty"`
	Stream        bool      `json:"stream"`
	StreamOptions struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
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
	// SessionID is stable for the persisted conversation and is sent to
	// providers that use it for routing and prompt caching.
	SessionID string
	HTTP      *http.Client
	presets   []Preset // all configured presets (cycling rotates through these)
	active    int      // index of the active preset
}

// Preset is one provider/model entry from the config file: an optional name
// (shown when cycling), an OpenAI-compatible base URL, an API key, and the
// model to use. All fields are optional; empty ones fall back to defaults.
type Preset struct {
	Name    string `json:"name"`
	BaseURL string `json:"base_url"`
	APIKey  string `json:"api_key"`
	Model   string `json:"model"`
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

// loadPresets reads the model presets from the XDG config home. A missing or
// malformed file yields no presets. Values may contain ${VAR} references,
// which are expanded from the environment so API keys can stay out of the
// file.
func loadPresets() []Preset {
	var cfg config
	data, err := os.ReadFile(configPath())
	if err != nil {
		return nil
	}
	_ = json.Unmarshal(data, &cfg)

	presets := cfg.Presets
	for i := range presets {
		presets[i].Name = os.ExpandEnv(presets[i].Name)
		presets[i].BaseURL = os.ExpandEnv(presets[i].BaseURL)
		presets[i].APIKey = os.ExpandEnv(presets[i].APIKey)
		presets[i].Model = os.ExpandEnv(presets[i].Model)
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

func newLLMClient() *LLMClient {
	c := &LLMClient{HTTP: &http.Client{Timeout: 5 * time.Minute}}

	// Start from the persisted active preset, else the first one.
	c.presets = loadPresets()
	if len(c.presets) > 0 {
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
	}

	// Env overrides the active preset (construction-time only; cycling between
	// presets applies the preset wholesale — an explicit user choice).
	c.BaseURL = firstNonEmpty(os.Getenv("DO_BASE_URL"), c.BaseURL, "https://api.openai.com/v1")
	c.Model = firstNonEmpty(os.Getenv("DO_MODEL"), c.Model, "gpt-4o")
	c.APIKey = firstNonEmpty(os.Getenv("DO_API_KEY"), c.APIKey)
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

// activePresetName returns the active preset's name ("" for the default).
func (c *LLMClient) activePresetName() string {
	if len(c.presets) == 0 || c.presets[c.active].Name == "" {
		return ""
	}
	return c.presets[c.active].Name
}

// ModelLabel renders the model for the status bar, e.g. "glm-5.2 (z.ai)" when
// the preset has a name, or just "gpt-4o" otherwise.
func (c *LLMClient) ModelLabel() string {
	if name := c.activePresetName(); name != "" && name != c.Model {
		return c.Model + " (" + name + ")"
	}
	return c.Model
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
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

	req, err := http.NewRequestWithContext(ctx, "POST", c.BaseURL+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return Message{}, nil, err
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

	resp, err := c.HTTP.Do(req)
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
			if onReasoning != nil {
				if d.Reasoning != "" {
					onReasoning(d.Reasoning)
				}
				if d.ReasoningContent != "" {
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
