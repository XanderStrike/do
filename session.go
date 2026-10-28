package main

// Session persistence: saves conversation to the XDG state home (default
// ~/.local/state), one file per working directory, resumes automatically.

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

// sessionData is the persisted session format: conversation messages (sans
// system prompt), plus session-wide totals (tokens + cost summed across all
// requests).
type sessionData struct {
	Messages  []Message `json:"messages"`
	Total     *Usage    `json:"total,omitempty"`
	SessionID string    `json:"session_id,omitempty"`
}

// newSessionID creates an opaque stable identifier for one persisted
// conversation. OpenCode Go accepts arbitrary session IDs.
func newSessionID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand failure is exceptionally unlikely; the process still needs
		// a usable identifier rather than silently disabling session affinity.
		sum := sha256.Sum256([]byte(strconv.FormatInt(time.Now().UnixNano(), 10)))
		return hex.EncodeToString(sum[:16])
	}
	return hex.EncodeToString(b)
}

// stateDir returns the do state directory under the XDG state home, honoring
// $XDG_STATE_HOME and falling back to ~/.local/state per the XDG spec.
func stateDir() string {
	dir := os.Getenv("XDG_STATE_HOME")
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			home = "."
		}
		dir = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(dir, "do")
}

// sessionPath returns the session file for cwd, stored under the XDG state
// home and keyed by a hash of the working directory so each directory keeps
// its own resumable session without dropping files into the repo.
func sessionPath(cwd string) string {
	sum := sha256.Sum256([]byte(cwd))
	name := hex.EncodeToString(sum[:8]) + ".json"
	return filepath.Join(stateDir(), name)
}

// saveSession writes the conversation (excluding the system prompt at index 0)
// and the session-wide totals to the per-directory session file in the XDG
// state home. Silently ignores errors — best-effort. No-op when ephemeral mode
// is active.
func saveSession(cwd string, conv *[]Message, total *Usage, sessionID string) {
	if ephemeral {
		return
	}
	if len(*conv) <= 1 {
		return
	}
	data, err := json.Marshal(sessionData{
		Messages:  (*conv)[1:],
		Total:     total,
		SessionID: sessionID,
	})
	if err != nil {
		return
	}
	// Atomic write: write to a temp file then rename, so a crash mid-write
	// can't leave a truncated session that would nuke history on resume.
	path := sessionPath(cwd)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return
	}
	os.Rename(tmp, path)
}

// loadSession reads the per-directory session file from the XDG state home.
// Returns messages (without system prompt) and session-wide totals, or nil if
// no session exists or it can't be parsed.
func loadSession(cwd string) ([]Message, *Usage, string) {
	data, err := os.ReadFile(sessionPath(cwd))
	if err != nil {
		return nil, nil, ""
	}
	var sd sessionData
	if err := json.Unmarshal(data, &sd); err != nil {
		return nil, nil, ""
	}
	return trimForResume(sd.Messages), sd.Total, sd.SessionID
}

// gapThreshold is how long a session must sit idle before the next prompt
// carries a note about the pause. A coffee break isn't worth the tokens; the
// model's assumption of continuity only starts to hurt after hours.
const gapThreshold = 30 * time.Minute

// gapNotePrefix marks the synthetic user message injected after a long pause.
// A plain user role is accepted by every endpoint; the prefix keeps the note
// out of rewind targets and lets the transcript render it as a dim status line
// instead of a real turn.
const gapNotePrefix = "[session resumed after "

// sessionAge reports how long it's been since the per-directory session file
// was last written, plus that timestamp. ok is false when no session exists.
// The file is written at turn end and on submit, so its mtime tracks "last
// activity" closely enough without storing a timestamp in the file.
func sessionAge(cwd string) (time.Duration, time.Time, bool) {
	fi, err := os.Stat(sessionPath(cwd))
	if err != nil {
		return 0, time.Time{}, false
	}
	return time.Since(fi.ModTime()), fi.ModTime(), true
}

// gapNote returns the synthetic user message that tells the model how long the
// session sat idle, or "" when the gap is under gapThreshold or negative (clock
// skew, or a session file restored from an older backup). The absolute
// timestamp matters as much as the duration: models do date arithmetic badly,
// and "3 days ago" alone doesn't say what "now" is.
func gapNote(last, now time.Time) string {
	gap := now.Sub(last)
	if last.IsZero() || gap < gapThreshold {
		return ""
	}
	return fmt.Sprintf("%s%s (last activity %s). Your earlier view of this directory may be stale; re-read files before assuming it still holds.]",
		gapNotePrefix, humanGap(gap), last.Format("2006-01-02 15:04 MST"))
}

// humanGap renders a duration coarsely — minutes/hours for short gaps, days
// plus leftover hours beyond that.
func humanGap(d time.Duration) string {
	switch {
	case d < time.Hour:
		return fmt.Sprintf("%d minutes", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("about %d hours", int(d.Hours()))
	default:
		days, hours := int(d.Hours())/24, int(d.Hours())%24
		if hours == 0 {
			return fmt.Sprintf("%d days", days)
		}
		return fmt.Sprintf("%d days %d hours", days, hours)
	}
}

// trimForResume drops trailing messages that would leave the conversation in
// an unresumable state — specifically an assistant tool_calls message whose
// matching tool results are missing (e.g. the turn was cancelled mid-loop).
// The OpenAI API returns a 400 when tool_calls aren't followed by results.
func trimForResume(msgs []Message) []Message {
	for len(msgs) > 0 {
		last := msgs[len(msgs)-1]
		switch last.Role {
		case "user":
			return msgs
		case "assistant":
			if len(last.ToolCalls) == 0 {
				return msgs
			}
			msgs = msgs[:len(msgs)-1]
		case "tool":
			// Count trailing tool results and the preceding assistant's calls.
			n := 1
			for len(msgs)-1-n >= 0 && msgs[len(msgs)-1-n].Role == "tool" {
				n++
			}
			a := len(msgs) - 1 - n
			if a < 0 || msgs[a].Role != "assistant" || len(msgs[a].ToolCalls) <= n {
				return msgs // complete (or can't tell) — leave as-is
			}
			msgs = msgs[:a] // incomplete — drop the partial sequence
		default:
			return msgs
		}
	}
	return msgs
}
