package main

// Tool definitions and dispatch for the four tools the agent can use:
// read_file, write_file, edit_file, and shell.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"
)

// maxToolResultChars caps tool results returned to the model.
const maxToolResultChars = 20000

// tailFrac is the fraction of the cap reserved for the tail when a tool
// result is truncated. The head gets the rest.
const tailFrac = 0.4

// tmpOutputCounter makes temp-file names unique within a process.
var tmpOutputCounter int

// saveFullOutput persists s to a uniquely-named temp file (mode 0600) so the
// model can surgically inspect truncated tool output without re-running the
// command. Returns the path, or nil if the write failed.
func saveFullOutput(s string) *string {
	tmpOutputCounter++
	path := filepath.Join(os.TempDir(), fmt.Sprintf("do-out-%d-%d.txt", os.Getpid(), tmpOutputCounter))
	if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
		return nil
	}
	return &path
}

// fullOutputHint is appended to truncated results so the model knows the full
// output is recoverable from a temp file.
func fullOutputHint(path string) string {
	return fmt.Sprintf("\n\n[full output saved to %s; inspect with read_file or head/tail]", path)
}

// truncateHeadTail cuts s to at most n runes using a head+tail window and an
// informative marker, instead of truncate's bare head-only cut. It keeps
// whole lines from the start and end of s (capped by the budget), joining
// them with a marker that reports how many lines/chars were dropped. If the
// first/last lines alone exceed the budget (single huge line), those sides
// fall back to a rune-based cut so the model always gets content.
func truncateHeadTail(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	// Reserve room for the marker so head+tail packing can't crowd it out.
	markerReserve := 64
	base := n - markerReserve
	tailChars := int(float64(base) * tailFrac)
	headChars := base - tailChars
	lines := strings.Split(s, "\n")

	// head: whole lines from the start within headChars. Count the join
	// separator (line + 1) so the final assembled string stays in budget.
	var head []string
	used := 0
	for _, l := range lines {
		if used+utf8.RuneCountInString(l)+1 > headChars {
			break
		}
		head = append(head, l)
		used += utf8.RuneCountInString(l) + 1
	}
	if used == 0 {
		// first line alone is bigger than the head budget
		head = []string{truncate(lines[0], headChars)}
		used = utf8.RuneCountInString(head[0]) + 1
	}

	// tail: whole lines from the end within tailChars.
	var tail []string
	usedT := 0
	for i := len(lines) - 1; i >= 0; i-- {
		if usedT+utf8.RuneCountInString(lines[i])+1 > tailChars {
			break
		}
		tail = append(tail, lines[i])
		usedT += utf8.RuneCountInString(lines[i]) + 1
	}
	if usedT == 0 {
		tail = []string{truncate(lines[len(lines)-1], tailChars)}
		usedT = utf8.RuneCountInString(tail[0]) + 1
	}
	for i, j := 0, len(tail)-1; i < j; i, j = i+1, j-1 {
		tail[i], tail[j] = tail[j], tail[i]
	}

	droppedChars := utf8.RuneCountInString(s) - (used + usedT)
	if droppedChars <= 0 {
		// budget holds everything as whole lines; just head-truncate
		return truncate(s, n)
	}
	droppedLines := len(lines) - (len(head) + len(tail))
	marker := fmt.Sprintf("...[truncated: %d lines / %d chars dropped]...", droppedLines, droppedChars)
	if utf8.RuneCountInString(marker)+used+usedT > n {
		marker = fmt.Sprintf("...[%d chars dropped]...", droppedChars)
	}
	out := strings.Join(head, "\n") + marker + strings.Join(tail, "\n")
	if utf8.RuneCountInString(out) > n {
		// shouldn't happen; guarantee the cap
		return truncate(s, n)
	}
	return out
}

// Tool is an OpenAI-style function tool definition.
type Tool struct {
	Type     string   `json:"type"`
	Function Function `json:"function"`
}

type Function struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

func tools() []Tool {
	return []Tool{
		{
			Type: "function",
			Function: Function{
				Name:        "read_file",
				Description: "Read the contents of a file at the given path. Returns the file contents as text. Optionally pass start_line and/or end_line (1-based, inclusive) to read a specific line range; without them the entire file is returned.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"path": map[string]any{
							"type":        "string",
							"description": "Path to the file to read. Relative paths are resolved against the working directory. A leading ~ expands to the home directory.",
						},
						"start_line": map[string]any{
							"type":        "integer",
							"description": "1-based line number to start reading from (inclusive). Omit to start at the beginning.",
						},
						"end_line": map[string]any{
							"type":        "integer",
							"description": "1-based line number to stop reading at (inclusive). Omit to read to the end of the file.",
						},
					},
					"required": []string{"path"},
				},
			},
		},
		{
			Type: "function",
			Function: Function{
				Name:        "write_file",
				Description: "Write content to a file at the given path, creating it if it doesn't exist or overwriting it if it does. Creates parent directories as needed.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"path": map[string]any{
							"type":        "string",
							"description": "Path to the file to write. A leading ~ expands to the home directory.",
						},
						"content": map[string]any{
							"type":        "string",
							"description": "The full content to write to the file.",
						},
					},
					"required": []string{"path", "content"},
				},
			},
		},
		{
			Type: "function",
			Function: Function{
				Name:        "edit_file",
				Description: "Edit a file by replacing an exact string. The old_string must appear exactly once in the file (unique match) so the edit is unambiguous. The new_string replaces it. Useful for small surgical edits without rewriting the whole file. Prefer read_file before editing.",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"path": map[string]any{
							"type":        "string",
							"description": "Path to the file to edit. Relative paths are resolved against the working directory. A leading ~ expands to the home directory.",
						},
						"old_string": map[string]any{
							"type":        "string",
							"description": "The exact text to find in the file. Must match uniquely (exactly one occurrence).",
						},
						"new_string": map[string]any{
							"type":        "string",
							"description": "The replacement text that replaces old_string.",
						},
					},
					"required": []string{"path", "old_string", "new_string"},
				},
			},
		},
		{
			Type: "function",
			Function: Function{
				Name:        "shell",
				Description: "Run a shell command via `bash -c`. Returns combined stdout and stderr. Use for running programs, git, listing files, etc. Commands run in the working directory. Commands are killed if they exceed timeout_seconds (default 60).",
				Parameters: map[string]any{
					"type": "object",
					"properties": map[string]any{
						"command": map[string]any{
							"type":        "string",
							"description": "The shell command to execute.",
						},
						"timeout_seconds": map[string]any{
							"type":        "integer",
							"description": "How long to let the command run before killing it, in seconds (30-600). Defaults to 60. Keep this as short as the command actually needs; only reach for a long timeout (several minutes) for genuinely slow operations like large builds, installs, or test suites. Don't pad it speculatively.",
						},
					},
					"required": []string{"command"},
				},
			},
		},
	}
}

// expandPath expands a leading ~ or ~user to the home directory. The shell
// isn't involved in the file tools, so the LLM's habit of writing ~/... would
// otherwise hit a literal "~" directory.
func expandPath(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err == nil {
			return filepath.Join(home, strings.TrimPrefix(p, "~"))
		}
	}
	return p
}

// runTool executes a tool call by name with raw JSON arguments and returns a
// string result (or an error message, which is also just a string for the LLM).
func runTool(ctx context.Context, name, argsJSON string) string {
	switch name {
	case "read_file":
		var a struct {
			Path      string `json:"path"`
			StartLine *int   `json:"start_line"`
			EndLine   *int   `json:"end_line"`
		}
		if err := json.Unmarshal([]byte(argsJSON), &a); err != nil {
			return "error parsing arguments: " + err.Error()
		}
		data, err := os.ReadFile(expandPath(a.Path))
		if err != nil {
			return "error: " + err.Error()
		}
		if a.StartLine == nil && a.EndLine == nil {
			content := string(data)
			if utf8.RuneCountInString(content) <= maxToolResultChars {
				return content
			}
			if p := saveFullOutput(content); p != nil {
				return truncateHeadTail(content, maxToolResultChars) + fullOutputHint(*p)
			}
			return truncateHeadTail(content, maxToolResultChars)
		}
		lines := strings.Split(string(data), "\n")
		start, end := 1, len(lines)
		if a.StartLine != nil {
			start = *a.StartLine
		}
		if a.EndLine != nil {
			end = *a.EndLine
		}
		if start < 1 {
			start = 1
		}
		if end > len(lines) {
			end = len(lines)
		}
		if start > end {
			return "error: start_line is after end_line"
		}
		return strings.Join(lines[start-1:end], "\n")

	case "write_file":
		var a struct {
			Path    string `json:"path"`
			Content string `json:"content"`
		}
		if err := json.Unmarshal([]byte(argsJSON), &a); err != nil {
			return "error parsing arguments: " + err.Error()
		}
		path := expandPath(a.Path)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return "error creating dirs: " + err.Error()
		}
		if err := os.WriteFile(path, []byte(a.Content), 0o644); err != nil {
			return "error: " + err.Error()
		}
		return fmt.Sprintf("wrote %d bytes to %s", len(a.Content), path)

	case "edit_file":
		var a struct {
			Path      string `json:"path"`
			OldString string `json:"old_string"`
			NewString string `json:"new_string"`
		}
		if err := json.Unmarshal([]byte(argsJSON), &a); err != nil {
			return "error parsing arguments: " + err.Error()
		}
		return editFile(expandPath(a.Path), a.OldString, a.NewString)

	case "shell":
		var a struct {
			Command        string `json:"command"`
			TimeoutSeconds int    `json:"timeout_seconds"`
		}
		if err := json.Unmarshal([]byte(argsJSON), &a); err != nil {
			return "error parsing arguments: " + err.Error()
		}
		timeout := 60 * time.Second
		if a.TimeoutSeconds != 0 {
			secs := a.TimeoutSeconds
			if secs < 30 {
				secs = 30
			}
			if secs > 600 {
				secs = 600
			}
			timeout = time.Duration(secs) * time.Second
		}
		ctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		cmd := exec.CommandContext(ctx, "bash", "-c", a.Command)
		// Put bash in its own process group and kill the whole group on
		// context cancellation. The default Cancel only kills bash itself,
		// leaving child processes (very common with `bash -c`) as orphans
		// that keep stdout open and make CombinedOutput hang. Killing the
		// group tears down the entire tree. WaitDelay closes any stubborn
		// pipes so a stuck grandchild can't block the read forever.
		cmd.Cancel = func() error {
			if cmd.Process == nil {
				return nil
			}
			return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		cmd.WaitDelay = 2 * time.Second
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		out, err := cmd.CombinedOutput()
		s := strings.TrimSpace(string(out))
		if err != nil {
			msg := err.Error()
			switch {
			case ctx.Err() == context.Canceled:
				msg = "command interrupted by user"
			case ctx.Err() == context.DeadlineExceeded:
				msg = fmt.Sprintf("command timed out after %ds", int(timeout.Seconds()))
			}
			if s == "" {
				return "error: " + msg
			}
			return s + "\n[error: " + msg + "]"
		}
		if s == "" {
			return "(no output)"
		}
		if utf8.RuneCountInString(s) <= maxToolResultChars {
			return s
		}
		// Persist the full output to a temp file so the model can inspect the
		// dropped middle surgically (read_file with ranges, or tail/head)
		// without re-running the command.
		if p := saveFullOutput(s); p != nil {
			return truncateHeadTail(s, maxToolResultChars) + fullOutputHint(*p)
		}
		// can't persist; fall back to a plain head+tail window
		return truncateHeadTail(s, maxToolResultChars)

	default:
		return "unknown tool: " + name
	}
}

// editFile performs an exact find-and-replace in a file. The old_string must
// appear exactly once so the edit is unambiguous. Returns a short summary on
// success or an error message string.
func editFile(path, oldStr, newStr string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return "error: " + err.Error()
	}
	content := string(data)

	count := strings.Count(content, oldStr)
	if count == 0 {
		return "error: old_string not found in " + path + ". Make sure it matches the file exactly (whitespace, indentation, etc.)."
	}
	if count > 1 {
		return fmt.Sprintf("error: old_string appears %d times in %s. Provide more context so it matches uniquely.", count, path)
	}

	updated := strings.Replace(content, oldStr, newStr, 1)
	if err := os.WriteFile(path, []byte(updated), 0o644); err != nil {
		return "error: " + err.Error()
	}
	return fmt.Sprintf("edited %s (replaced %d bytes with %d bytes)", path, len(oldStr), len(newStr))
}
