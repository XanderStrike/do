package main

// Minimal OpenAI-compatible chat completions client with tool calling and
// streaming. Works with OpenAI, OpenRouter, local servers (Ollama, LM Studio),
// etc. Configure via $XDG_CONFIG_HOME/do/config.json (base_url, api_key,
// model) or env: DO_BASE_URL, DO_API_KEY, DO_MODEL — env wins over the file,
// the file wins over the built-in defaults.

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
	PromptTokens     int `json:"prompt_tokens"`
	CompletionTokens int `json:"completion_tokens"`
	TotalTokens      int `json:"total_tokens"`
}

type completionRequest struct {
	Model         string    `json:"model"`
	Messages      []Message `json:"messages"`
	Tools         []Tool    `json:"tools,omitempty"`
	Stream        bool      `json:"stream"`
	StreamOptions struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options,omitempty"`
}

// streamChunk is one SSE data payload from a streaming completion.
type streamChunk struct {
	Choices []struct {
		Delta struct {
			Role             string `json:"role"`
			Content          string `json:"content"`
			Reasoning        string `json:"reasoning"`
			ReasoningContent string `json:"reasoning_content"`
			ToolCalls []struct {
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
	HTTP    *http.Client
}

// config is the model configuration read from the XDG config home. All fields
// are optional; environment variables take precedence over the file, which
// takes precedence over the built-in defaults.
type config struct {
	BaseURL string `json:"base_url"`
	APIKey  string `json:"api_key"`
	Model   string `json:"model"`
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

// loadConfig reads the model config from the XDG config home. A missing or
// malformed file yields an empty config (defaults apply). Values may contain
// ${VAR} references, which are expanded from the environment so API keys can
// stay out of the file.
func loadConfig() config {
	var cfg config
	data, err := os.ReadFile(configPath())
	if err != nil {
		return cfg
	}
	_ = json.Unmarshal(data, &cfg)
	cfg.BaseURL = os.ExpandEnv(cfg.BaseURL)
	cfg.APIKey = os.ExpandEnv(cfg.APIKey)
	cfg.Model = os.ExpandEnv(cfg.Model)
	return cfg
}

func newLLMClient() *LLMClient {
	cfg := loadConfig()
	base := os.Getenv("DO_BASE_URL")
	if base == "" {
		base = cfg.BaseURL
	}
	if base == "" {
		base = "https://api.openai.com/v1"
	}
	model := os.Getenv("DO_MODEL")
	if model == "" {
		model = cfg.Model
	}
	if model == "" {
		model = "gpt-4o"
	}
	key := os.Getenv("DO_API_KEY")
	if key == "" {
		key = cfg.APIKey
	}
	return &LLMClient{
		BaseURL: base,
		APIKey:  key,
		Model:   model,
		HTTP:    &http.Client{Timeout: 5 * time.Minute},
	}
}

// CompleteStream sends the conversation as a streaming request and returns
// the fully assembled assistant message (content + tool calls) and token
// usage. onReasoning is called with each reasoning/reasoning_content delta
// as it arrives (may be nil). Content is accumulated silently and returned
// at the end — only reasoning tokens are surfaced mid-stream, for the
// thinking marquee.
func (c *LLMClient) CompleteStream(ctx context.Context, messages []Message, onReasoning func(string)) (Message, *Usage, error) {
	body, err := json.Marshal(completionRequest{
		Model:    c.Model,
		Messages: messages,
		Tools:    tools(),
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
