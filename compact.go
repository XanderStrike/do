package main

// /compact — slash-command context compaction, loosely inspired by pi's
// compaction.ts but rudimentary: keep the most recent turns that fit within a
// token budget verbatim, summarize everything older with a single no-tools LLM
// call, and splice the summary in as a user message. Runs only when the user
// types /compact; no automatic triggering.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
)

// keepRecentTokens is the estimated-token budget of recent conversation kept
// verbatim when compacting. Everything older gets summarized. Uses the same
// conservative chars/4 estimate as pi.
const keepRecentTokens = 8000

// compactMarker prefixes the summary message that replaces compacted history
// so it renders distinctly and is recognizable across session resumes.
const compactMarker = "[compacted earlier conversation]"

// compactDoneMsg carries the rebuilt conversation from the compaction
// goroutine back to the TUI.
type compactDoneMsg struct {
	conv         []Message
	usage        *Usage
	summarized   int // number of messages replaced by the summary
	tokensBefore int // estimated history tokens before compaction
	tokensAfter  int // estimated history tokens after compaction
}

// estimateTokens is a conservative chars/4 token estimate (pi uses the same
// heuristic — it overestimates, which is the safe direction).
func estimateTokens(s string) int {
	return (utf8.RuneCountInString(s) + 3) / 4
}

func messageTokens(m Message) int {
	n := estimateTokens(m.Content)
	for _, tc := range m.ToolCalls {
		n += estimateTokens(tc.Function.Name + " " + tc.Function.Arguments)
	}
	return n
}

func estimateConvTokens(msgs []Message) int {
	total := 0
	for _, m := range msgs {
		total += messageTokens(m)
	}
	return total
}

// findCutPoint returns the index of the oldest message to keep: the oldest
// user message (turn start) whose entire tail fits within keepRecentTokens.
// Everything before the cut is summarized. Tool results are never cut across
// — cutting only ever happens at a user message, so whole turns stay intact.
// Returns -1 when even the newest turn alone exceeds the budget (summarize
// the whole conversation), and 1 when the whole conversation fits (nothing to
// compact).
func findCutPoint(msgs []Message) int {
	cut := -1
	tail := 0
	for i := len(msgs) - 1; i >= 1; i-- {
		tail += messageTokens(msgs[i])
		if msgs[i].Role == "user" && tail <= keepRecentTokens {
			cut = i
		}
	}
	return cut
}

// runCompact summarizes the older portion of the conversation and replaces it
// with a compacted summary, keeping the recent tail verbatim. Runs on a
// goroutine (like runAgent); sends compactDoneMsg on success.
func runCompact(send func(any), llm *LLMClient, conv *[]Message, ctx context.Context) {
	msgs := *conv
	cut := findCutPoint(msgs)
	if cut == 1 {
		send(stopMsg{note: fmt.Sprintf(
			"conversation is small (≈%s tokens) — nothing to compact",
			comma(estimateConvTokens(msgs[1:])))})
		return
	}
	if cut == -1 {
		cut = len(msgs) // even the newest turn is over budget: summarize all
	}
	if cut <= 1 { // nothing before the cut to summarize
		send(stopMsg{note: "nothing to compact"})
		return
	}

	toSummarize := msgs[1:cut]
	resp, usage, err := llm.CompletePlain(ctx, []Message{{
		Role:    "user",
		Content: summarizePrompt(serializeConversation(toSummarize)),
	}}, func(reasoning string) {
		send(thinkingDeltaMsg{text: reasoning})
	})
	if err != nil {
		if ctx.Err() != nil {
			send(stopMsg{note: "compaction interrupted by user"})
			return
		}
		send(errMsg{err})
		return
	}
	send(thinkingEndMsg{})

	summary := strings.TrimSpace(resp.Content)
	if summary == "" {
		send(errMsg{fmt.Errorf("compaction returned an empty summary")})
		return
	}
	if files := formatFileOps(extractFileOps(toSummarize)); files != "" {
		summary += "\n\n" + files
	}

	newMsgs := make([]Message, 0, 2+len(msgs)-cut)
	newMsgs = append(newMsgs, msgs[0]) // system prompt
	newMsgs = append(newMsgs, Message{Role: "user", Content: compactMarker + "\n\n" + summary})
	newMsgs = append(newMsgs, msgs[cut:]...)

	send(compactDoneMsg{
		conv:         newMsgs,
		usage:        usage,
		summarized:   cut - 1,
		tokensBefore: estimateConvTokens(msgs[1:]),
		tokensAfter:  estimateConvTokens(newMsgs[1:]),
	})
}

// summarizationInstructions is adapted from pi's SUMMARIZATION_PROMPT: a
// structured checkpoint another LLM can use to continue the work.
const summarizationInstructions = `The messages above are an earlier portion of a conversation that is being compacted. Create a structured summary that will replace them so the work can continue.

Use this EXACT format:

## Goal
[What is the user trying to accomplish? Can be multiple items if the session covers different tasks.]

## Constraints & Preferences
- [Any constraints, preferences, or requirements mentioned by the user]
- [(none) if none]

## Progress
### Done
- [x] [Completed tasks/changes]
### In Progress
- [ ] [Current work]
### Blocked
- [Issues preventing progress, if any]

## Key Decisions
- [Decision]: [Brief rationale]

## Next Steps
1. [Ordered list of what should happen next]

## Critical Context
- [Any data, examples, or references needed to continue: exact file paths, function names, error messages]
- [(none) if not applicable]

Keep each section concise. Preserve exact file paths, function names, and error messages.`

func summarizePrompt(conversation string) string {
	return "<conversation>\n" + conversation + "\n</conversation>\n\n" + summarizationInstructions
}

// maxSummaryChars caps each message when serializing for the summarization
// prompt, so a giant tool result can't blow up the request. Full content isn't
// needed to summarize (pi does the same).
const maxSummaryChars = 4000

func truncateForSummary(s string) string {
	if utf8.RuneCountInString(s) <= maxSummaryChars {
		return s
	}
	return string([]rune(s)[:maxSummaryChars]) + "\n\n[... truncated]"
}

// serializeConversation renders messages as plain text for the summarization
// prompt: role-prefixed, with tool results paired to the preceding tool call.
func serializeConversation(msgs []Message) string {
	var b strings.Builder
	var pending []string // names of the current assistant message's tool calls
	for _, m := range msgs {
		switch m.Role {
		case "user":
			fmt.Fprintf(&b, "## user\n%s\n\n", truncateForSummary(m.Content))
		case "assistant":
			if m.Content != "" {
				fmt.Fprintf(&b, "## assistant\n%s\n\n", truncateForSummary(m.Content))
			}
			pending = pending[:0]
			for _, tc := range m.ToolCalls {
				fmt.Fprintf(&b, "## assistant tool call: %s\n%s\n\n",
					tc.Function.Name, truncateForSummary(tc.Function.Arguments))
				pending = append(pending, tc.Function.Name)
			}
		case "tool":
			name := "tool result"
			if len(pending) > 0 {
				name = "tool result: " + pending[0]
				pending = pending[1:]
			}
			fmt.Fprintf(&b, "## %s\n%s\n\n", name, truncateForSummary(m.Content))
		}
	}
	return strings.TrimSpace(b.String())
}

// extractFileOps collects the file paths touched by tool calls in the messages
// being compacted, so the summary can tell the model what it was working on.
// Shell commands are skipped — can't reliably parse them (rudimentary).
func extractFileOps(msgs []Message) (read, modified []string) {
	seen := map[string]bool{}
	add := func(list *[]string, p string) {
		p = strings.TrimSpace(p)
		if p == "" || seen[p] {
			return
		}
		seen[p] = true
		*list = append(*list, p)
	}
	for _, m := range msgs {
		for _, tc := range m.ToolCalls {
			var a struct {
				Path string `json:"path"`
			}
			if err := json.Unmarshal([]byte(tc.Function.Arguments), &a); err != nil {
				continue
			}
			switch tc.Function.Name {
			case "read_file":
				add(&read, a.Path)
			case "write_file", "edit_file":
				add(&modified, a.Path)
			}
		}
	}
	return read, modified
}

// formatFileOps renders the files-touched section appended to the summary.
// Empty when no file tools were used in the compacted range.
func formatFileOps(read, modified []string) string {
	var b strings.Builder
	b.WriteString("## Files touched\n")
	if len(read) > 0 {
		b.WriteString("- read: " + strings.Join(read, ", ") + "\n")
	}
	if len(modified) > 0 {
		b.WriteString("- modified: " + strings.Join(modified, ", ") + "\n")
	}
	return strings.TrimSpace(b.String())
}
