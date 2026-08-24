package main

// Rewind: Option+Up / Option+Down step the session back/forward between user
// messages while idle. The selected turn's text loads into the input textarea
// for editing; Enter resubmits it, discarding everything after that point.
// Esc (or stepping past the newest turn) cancels and restores the live view.

import (
	"fmt"
	"strings"
)

// rewindTargets returns the indices into conv of rewindable user messages —
// any "user" role message that isn't a compaction summary. Interrupted-turn
// notes count: retrying from one is a common reason to rewind.
func rewindTargets(conv []Message) []int {
	var out []int
	for i, msg := range conv {
		if msg.Role == "user" && !strings.HasPrefix(msg.Content, compactMarker) {
			out = append(out, i)
		}
	}
	return out
}

// rewindPos returns the position of the current selection within the rewind
// targets, or -1 if it's gone (conversation changed underneath us).
func rewindPos(conv []Message, sel int) int {
	targets := rewindTargets(conv)
	for i, idx := range targets {
		if idx == sel {
			return i
		}
	}
	return -1
}

// renderTranscript rebuilds the viewport blocks from the conversation up to
// (not including) index upto, appending the rewind banner at the cut point.
// Live blocks don't map 1:1 to messages (tool start/result each append one),
// so rewind re-renders from history instead of slicing m.blocks.
func (m *model) renderTranscript(upto int) {
	m.blocks = nil
	for _, msg := range (*m.conv)[:upto] {
		if b := renderHistoryBlock(msg); b != "" {
			m.blocks = append(m.blocks, b)
		}
	}
	m.blocks = append(m.blocks, m.rewindBanner())
}

// rewindBanner renders the cut-point banner shown at the bottom of the
// transcript while rewinding.
func (m *model) rewindBanner() string {
	targets := rewindTargets(*m.conv)
	pos := rewindPos(*m.conv, m.rewinding)
	return dimStyle.Render(fmt.Sprintf(
		"↺ rewinding %d/%d — opt+↑/↓ move · enter resend · esc cancel",
		pos+1, len(targets)))
}

// rewindUp / rewindDown are the Update-facing entry points for opt+up/opt+down:
// start rewind mode at the newest user message on the first opt+up.
func (m *model) rewindUp() {
	if m.rewinding < 0 {
		m.rewindStart()
		return
	}
	m.rewindMove(-1)
}

func (m *model) rewindDown() {
	m.rewindMove(1)
}

// rewindStart enters rewind mode at the newest user message. No-op when busy
// or when there's nothing to rewind to.
func (m *model) rewindStart() {
	if m.busy || m.rewinding >= 0 {
		return
	}
	targets := rewindTargets(*m.conv)
	if len(targets) == 0 {
		return
	}
	m.rewindSaved = m.ta.Value()
	m.rewinding = targets[len(targets)-1]
	m.ta.SetValue((*m.conv)[m.rewinding].Content)
	m.ta.CursorEnd()
	m.renderTranscript(m.rewinding)
	m.refreshViewportBottom()
}

// rewindMove steps the selection by delta user messages (opt+up: -1, opt+down:
// +1). Stepping past the newest turn exits rewind mode and restores everything:
// full transcript, textarea content, scroll position.
func (m *model) rewindMove(delta int) {
	if m.rewinding < 0 || m.busy {
		return
	}
	targets := rewindTargets(*m.conv)
	pos := rewindPos(*m.conv, m.rewinding)
	if pos < 0 {
		m.rewinding = -1
		m.rebuildTranscript()
		m.refreshViewport()
		return
	}
	next := pos + delta
	if next >= len(targets) {
		m.rewindCancel()
		return
	}
	if next < 0 {
		return
	}
	m.rewinding = targets[next]
	m.ta.SetValue((*m.conv)[m.rewinding].Content)
	m.ta.CursorEnd()
	m.renderTranscript(m.rewinding)
	m.refreshViewportBottom()
}

// rewindCancel exits rewind mode without changing the conversation: full
// transcript, textarea content, scroll position.
func (m *model) rewindCancel() {
	if m.rewinding < 0 {
		return
	}
	m.rewinding = -1
	m.ta.SetValue(m.rewindSaved)
	m.ta.CursorEnd()
	m.rebuildTranscript()
	m.refreshViewport()
}

// rewindSubmit truncates the conversation to just before the selected message
// and resubmits the edited text as the new user turn. Everything after the cut
// is discarded — including from the session file, via submit's save.
func (m *model) rewindSubmit(text string) {
	// Defensive bounds check: rewind state should always point at a valid
	// user message (Ctrl+L cancels rewind before clearing the session).
	if m.rewinding < 1 || m.rewinding > len(*m.conv) {
		m.rewinding = -1
		return
	}
	*m.conv = (*m.conv)[:m.rewinding]
	m.rewinding = -1
	// Note: session cost totals are kept — spent dollars stay spent, even
	// though the discarded tail's tokens no longer count toward the ctx
	// estimate (which is derived from the conversation on each render).
	// Drop the rewind banner: rebuild from the truncated history before
	// submit appends the new "● you" block.
	m.rebuildTranscript()
	m.submit(text)
}

// rebuildTranscript re-renders all blocks from the conversation (sans system
// prompt). Used when leaving rewind mode.
func (m *model) rebuildTranscript() {
	m.blocks = nil
	for _, msg := range (*m.conv)[1:] {
		if b := renderHistoryBlock(msg); b != "" {
			m.blocks = append(m.blocks, b)
		}
	}
}

// rewindLabel renders the status-bar position indicator, e.g. " - ↺ 2/7".
// Empty string when not rewinding.
func (m *model) rewindLabel() string {
	if m.rewinding < 0 {
		return ""
	}
	targets := rewindTargets(*m.conv)
	pos := rewindPos(*m.conv, m.rewinding)
	return dimStyle.Render(fmt.Sprintf(" - ↺ %d/%d", pos+1, len(targets)))
}
