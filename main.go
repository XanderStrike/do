package main

// A super-minimal terminal coding agent built with Bubble Tea.
//
// Four tools: read_file, write_file, edit_file, shell. Talks to any OpenAI-compatible
// chat completions endpoint. See README.md for config.

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/charmbracelet/bubbles/spinner"
	"github.com/charmbracelet/bubbles/textarea"
	"github.com/charmbracelet/bubbles/viewport"
	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/glamour"
	"github.com/charmbracelet/lipgloss"
	"github.com/charmbracelet/x/ansi"
	"github.com/muesli/termenv"
)

var (
	userStyle      = lipgloss.NewStyle().Foreground(lipgloss.Color("63")).Bold(true)
	assistantStyle = lipgloss.NewStyle().Foreground(lipgloss.Color("36")).Bold(true)
	toolStyle      = lipgloss.NewStyle().Foreground(lipgloss.Color("220"))
	resultStyle    = lipgloss.NewStyle().Foreground(lipgloss.Color("245"))
	dimStyle       = lipgloss.NewStyle().Foreground(lipgloss.Color("241"))
	errStyle       = lipgloss.NewStyle().Foreground(lipgloss.Color("203")).Bold(true)
	steerStyle     = lipgloss.NewStyle().Foreground(lipgloss.Color("141")).Bold(true)
)

// ephemeral disables session file read/write when set.
var ephemeral bool

type model struct {
	llm      *LLMClient
	cwd      string
	conv     *[]Message // conversation history (shared with agent goroutine via pointer)
	total    *Usage     // session-wide totals: cost summed across all requests (persisted)
	blocks   []string   // rendered conversation lines for the viewport
	viewport viewport.Model
	ta       textarea.Model
	spinner  spinner.Model
	busy     bool
	steering []string // queued user messages to inject when the current turn ends
	width    int
	height   int
	err      string
	cancel   context.CancelFunc // cancel the current agent turn (nil if idle)
	thinking bool               // marquee visible (model emitting reasoning tokens)
	thinkBuf string             // accumulated reasoning text (display only, not persisted)
	// While a tool runs its transcript line shows an animated icon; runIcon
	// is the frame index (-1 when idle). runBlock is the blocks index of the
	// animated line; runName/runArgs let the frame tick re-render it.
	runIcon  int
	runBlock int
	runName  string
	runArgs  string

	// Rewind state (see rewind.go): while rewinding >= 0 the transcript is
	// rendered up to the selected user message and the textarea holds its
	// text for editing. Enter resubmits, Esc/opt+down past the end cancels.
	rewinding   int    // index into conv of the selected user message, -1 when off
	rewindSaved string // textarea content to restore on cancel
	branch      string // cached git branch, refreshed at turn end (see idle)
	// lastActivity is when this session last saw a turn (wall clock, not
	// monotonic — a laptop sleep should count as a gap). One long gap gets one
	// synthetic note in the conversation; see gapNote in session.go.
	lastActivity time.Time

	// modelNote is true while the last transcript block is a "↻ model" switch
	// note, so consecutive switches rewrite it in place instead of stacking.
	modelNote bool
	// turnLimit is true after the agent hits the tool-loop limit; an empty
	// Enter resumes the same conversation with a fresh loop.
	turnLimit bool
	// zen is the OpenCode Zen quota, shown in the status bar after ctx for
	// Zen presets. Refreshed at startup, on preset switch, at turn end, and
	// periodically while a turn runs (so long tasks see it move).
	zen *ZenUsage
}

// mdRenderer renders assistant markdown to ANSI. Word wrap is disabled here
// (WithWordWrap(0)): the viewport's ansi.Wrap pass in refreshViewport wraps at
// the live width, so resizing still reflows. The theme matches the terminal
// background via termenv (deliberately not WithAutoStyle, which degrades to
// literal markdown when os.Stdout isn't a terminal).
var mdRenderer, _ = glamour.NewTermRenderer(glamour.WithStandardStyle(mdStyle()), glamour.WithWordWrap(0))

func mdStyle() string {
	if termenv.HasDarkBackground() {
		return "dark"
	}
	return "light"
}

// renderMarkdown renders markdown to ANSI for display, falling back to the
// raw text if rendering fails.
func renderMarkdown(s string) string {
	out, err := mdRenderer.Render(s)
	if err != nil {
		return s
	}
	return strings.Trim(out, "\n")
}

// Messages exchanged between the agent goroutine and the TUI.
type assistantMsg struct{ text string }
type toolStartMsg struct{ name, args string }
type toolResultMsg struct{ name, args, result string }
type toolDoneMsg struct{ name, args string } // tool finished; freeze its icon
type runIconTickMsg struct{}                 // advance the running tool's icon
type usageMsg struct{ usage *Usage }
type errMsg struct{ err error }
type doneMsg struct{}
type turnLimitMsg struct{}
type stopMsg struct{ note string } // user pressed Esc to stop generation
type thinkingDeltaMsg struct{ text string }
type thinkingEndMsg struct{}
type updateMsg struct{ text string } // self-update result from the startup check
type zenUsageMsg struct{ usage *ZenUsage }
type zenTickMsg struct{} // periodic Zen quota refresh while a turn runs

func initialModel() model {
	cwd, _ := os.Getwd()

	vp := viewport.New(80, 20)
	vp.SetContent("")

	ta := textarea.New()
	ta.Placeholder = "Ask me to build something... (Enter to send, Tab to complete, Opt+←/→ to switch model, Esc to stop/quit, Ctrl+L to clear session, Ctrl+C to force quit, /help for commands)"
	ta.Focus()
	ta.CharLimit = 0
	ta.ShowLineNumbers = false
	ta.SetHeight(3)
	ta.FocusedStyle.CursorLine = lipgloss.NewStyle()
	ta.BlurredStyle.CursorLine = lipgloss.NewStyle()

	sp := spinner.New()
	sp.Spinner = spinner.Dot

	llm := newLLMClient()
	llm.SessionID = newSessionID()
	msgs := []Message{{Role: "system", Content: systemPrompt(cwd, loadAgentsContext(cwd))}}

	m := model{
		llm:       llm,
		cwd:       cwd,
		conv:      &msgs,
		viewport:  vp,
		ta:        ta,
		spinner:   sp,
		blocks:    []string{},
		rewinding: -1,
		branch:    gitBranch(cwd),
		runIcon:   -1,

		lastActivity: time.Now(),
	}

	// Resume session from the XDG state home (unless --ephemeral).
	if !ephemeral {
		if prior, total, sessionID := loadSession(cwd); len(prior) > 0 {
			msgs = append(msgs, prior...)
			m.total = total
			if sessionID != "" {
				llm.SessionID = sessionID
			}
			if _, mod, ok := sessionAge(cwd); ok {
				m.lastActivity = mod
			}
			m.rebuildBlocks(prior)
			m.refreshViewport()
		}
	}

	return m
}

func systemPrompt(cwd, agentsContext string) string {
	prompt := fmt.Sprintf(`You are a minimal terminal coding agent. You operate inside the directory: %s

Current date and time: %s

You have four tools:
- read_file(path, start_line?, end_line?): read a file's contents; start_line/end_line (1-based, inclusive) are optional
- write_file(path, content): write a file (creates parents, overwrites)
- edit_file(path, old_string, new_string): surgical find-and-replace in a file (old_string must match uniquely)
- shell(command): run a shell command via bash -c

Use the tools to inspect, edit, and run code to fulfill the user's request. Be concise.
Prefer reading files before editing. Prefer shell commands like ls, rg, git, jq to explore.
When you make changes, summarize what you did briefly.

Your model/provider is configured in ~/.config/do/config.json (or $XDG_CONFIG_HOME/do/config.json) as a list of presets: {"name", "base_url", "api_key", "model"} — ${VAR} expands from the environment.`, cwd, time.Now().Format("2006-01-02 15:04:05 MST"))
	if agentsContext != "" {
		prompt += "\n\n" + agentsContext
	}
	return prompt
}

// loadAgentsContext reads AGENTS.md files from cwd up to the filesystem root
// plus ~/AGENTS.md even when cwd is outside the home tree, and concatenates
// them root-first so the nearest (cwd) file is last (most specific). Returns
// an empty string if none are found.
func loadAgentsContext(cwd string) string {
	var paths []string
	dir := cwd
	for {
		paths = append(paths, filepath.Join(dir, "AGENTS.md"))
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	// Always include ~/AGENTS.md; appended only when the walk didn't already
	// pass through home, so it lands first (least specific) after reversing.
	if home, err := os.UserHomeDir(); err == nil {
		p := filepath.Join(home, "AGENTS.md")
		found := false
		for _, q := range paths {
			if q == p {
				found = true
				break
			}
		}
		if !found {
			paths = append(paths, p)
		}
	}

	var parts []string
	// Walk root-first so cwd's AGENTS.md appears last (most specific wins).
	for i := len(paths) - 1; i >= 0; i-- {
		data, err := os.ReadFile(paths[i])
		if err != nil {
			continue
		}
		s := strings.TrimSpace(string(data))
		if s == "" {
			continue
		}
		parts = append(parts, s)
	}
	if len(parts) == 0 {
		return ""
	}
	return "# AGENTS.md context\n\n" + strings.Join(parts, "\n\n---\n\n")
}

func (m model) Init() tea.Cmd {
	return tea.Batch(textarea.Blink, m.spinner.Tick, tea.SetWindowTitle(windowTitle(m.cwd)), checkUpdateCmd(), m.zenUsageCmd(), m.zenTickCmd())
}

// zenRefreshInterval is how often the Zen quota refreshes during a long turn.
const zenRefreshInterval = 60 * time.Second

// zenTickCmd schedules the next periodic Zen quota refresh. It always
// reschedules (so it survives a mid-session switch to a Zen preset); the
// handler decides whether to fetch. Like the spinner tick, it runs for the
// life of the program — a 60s timer is cheap and keeps things simple.
func (m *model) zenTickCmd() tea.Cmd {
	return tea.Tick(zenRefreshInterval, func(time.Time) tea.Msg { return zenTickMsg{} })
}

// zenUsageCmd fetches OpenCode Zen quota for the active preset. Returns nil
// (no fetch, no message) for non-Zen presets; failures are silent — the
// status bar just keeps whatever it had.
func (m *model) zenUsageCmd() tea.Cmd {
	if !m.llm.IsZenGo() {
		return nil
	}
	base, key := m.llm.BaseURL, m.llm.APIKey
	return func() tea.Msg {
		u, err := fetchZenUsage(base, key)
		if err != nil || u == nil {
			return nil
		}
		return zenUsageMsg{usage: u}
	}
}

// checkUpdateCmd kicks off the (throttled) self-update check on TUI startup.
// Returns nil when there's nothing to report so the user isn't spammed.
func checkUpdateCmd() tea.Cmd {
	return func() tea.Msg {
		text, _ := autoUpdate()
		if text == "" {
			return nil
		}
		return updateMsg{text: text}
	}
}

func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	var cmds []tea.Cmd

	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width = msg.Width
		m.height = msg.Height
		m.resize()
		return m, nil

	case tea.KeyMsg:
		switch msg.Type {
		case tea.KeyCtrlC:
			return m, tea.Quit
		case tea.KeyCtrlZ: // raw mode eats the kernel's ^Z, suspend manually
			return m, tea.Suspend
		case tea.KeyUp:
			if msg.Alt { // plain arrows fall through to the textarea
				m.rewindUp() // no-ops while busy
				return m, nil
			}
		case tea.KeyDown:
			if msg.Alt {
				m.rewindDown()
				return m, nil
			}
		case tea.KeyCtrlL:
			if !m.busy {
				m.rewindCancel()
				m.resetSession()
			}
			return m, nil
		case tea.KeyTab:
			if !m.busy {
				m.tabComplete()
			}
			return m, nil
		case tea.KeyLeft:
			if msg.Alt && !m.busy {
				return m, m.cyclePreset(-1)
			}
		case tea.KeyRight:
			if msg.Alt && !m.busy {
				return m, m.cyclePreset(1)
			}
		case tea.KeyEsc:
			if m.rewinding >= 0 {
				m.rewindCancel()
				return m, nil
			}
			if m.busy {
				if m.cancel != nil {
					m.cancel()
				}
				return m, nil // stop generation, don't quit
			}
			return m, tea.Quit
		case tea.KeyEnter:
			if m.rewinding >= 0 {
				if text := strings.TrimSpace(m.ta.Value()); text != "" {
					m.ta.Reset()
					m.rewindSubmit(text)
				}
				return m, nil
			}
			if m.turnLimit && strings.TrimSpace(m.ta.Value()) == "" {
				m.submitContinuation()
				return m, nil
			}
			if m.ta.Value() != "" {
				input := strings.TrimSpace(m.ta.Value())
				m.ta.Reset()
				if strings.HasPrefix(input, "/") {
					if m.busy {
						m.appendBlock(dimStyle.Render("busy — command ignored"))
						m.refreshViewport()
					} else {
						m.runCommand(input)
					}
					return m, nil
				}
				if m.busy {
					// Queue as steering and interrupt the current generation
					// so the correction is injected immediately.
					m.steering = append(m.steering, input)
					m.appendBlock(steerStyle.Render("↳ queued") + "\n" + input)
					m.refreshViewport()
					if m.cancel != nil {
						m.cancel()
					}
					return m, nil
				}
				m.submit(input)
				return m, nil
			}
		}

	case spinner.TickMsg:
		var cmd tea.Cmd
		m.spinner, cmd = m.spinner.Update(msg)
		cmds = append(cmds, cmd)

	case assistantMsg:
		m.appendBlock(assistantStyle.Render("● assistant") + "\n" + renderMarkdown(msg.text))
		m.refreshViewport()

	case usageMsg:
		m.total = addUsage(m.total, msg.usage)

	case thinkingDeltaMsg:
		if !m.thinking {
			m.thinking = true
			m.resize()
		}
		m.thinkBuf += msg.text
		m.refreshViewport()

	case thinkingEndMsg:
		m.clearThinking()

	case updateMsg:
		if msg.text != "" {
			m.appendBlock(dimStyle.Render(msg.text))
			m.refreshViewport()
		}

	case zenUsageMsg:
		m.zen = msg.usage
		// statusBar() renders every frame off cached state, so no refresh
		// needed — the next tick picks it up.

	case zenTickMsg:
		// Refresh quota mid-turn so it moves during long tasks; idle turns
		// catch up at turn end. Reschedule unconditionally.
		if m.busy && m.llm.IsZenGo() {
			cmds = append(cmds, m.zenUsageCmd())
		}
		cmds = append(cmds, m.zenTickCmd())

	case toolStartMsg:
		m.runIcon = 0
		m.runBlock = len(m.blocks)
		m.runName = msg.name
		m.runArgs = msg.args
		m.appendBlock(toolStyle.Render(renderRunIcon(true, 0)+" "+msg.name+" ") + dimStyle.Render(truncateOneLine(msg.args)))
		m.refreshViewport()
		cmds = append(cmds, m.runIconTick())

	case toolDoneMsg:
		m.runIcon = -1
		m.runName, m.runArgs = "", ""
		if m.runBlock < len(m.blocks) {
			m.blocks[m.runBlock] = toolStyle.Render("✓ "+msg.name+" ") + dimStyle.Render(truncateOneLine(msg.args))
		}
		m.refreshViewport()

	case runIconTickMsg:
		if m.runIcon < 0 {
			break // stray tick after the tool finished
		}
		m.runIcon++
		if m.runBlock < len(m.blocks) {
			m.blocks[m.runBlock] = toolStyle.Render(renderRunIcon(true, m.runIcon)+" "+m.runName+" ") + dimStyle.Render(truncateOneLine(m.runArgs))
		}
		m.refreshViewport()
		cmds = append(cmds, m.runIconTick())

	case toolResultMsg:
		m.appendBlock(resultStyle.Render(indent(truncateLines(msg.result, maxResultLines))))
		m.refreshViewport()

	case errMsg:
		m.err = msg.err.Error()
		m.appendBlock(errStyle.Render("error: " + msg.err.Error()))
		m.refreshViewport()
		m.turnEnd(true) // keep err set so View keeps showing the error state

	case compactDoneMsg:
		*m.conv = msg.conv
		m.total = addUsage(m.total, msg.usage)
		// Rebuild the transcript from the new history: the summary message
		// replaces the compacted blocks, recent turns re-render as-is.
		m.rebuildBlocks((*m.conv)[1:], dimStyle.Render(fmt.Sprintf(
			"↳ compacted: %d messages → summary (≈%s → ≈%s tokens)",
			msg.summarized, comma(msg.tokensBefore), comma(msg.tokensAfter))))
		m.refreshViewportBottom()
		m.turnEnd(false)
		cmds = append(cmds, m.zenUsageCmd())

	case doneMsg:
		m.turnEnd(false)
		cmds = append(cmds, m.zenUsageCmd())
	case turnLimitMsg:
		m.idle()
		m.err = ""
		m.turnLimit = true
		m.appendBlock(dimStyle.Render(fmt.Sprintf("turn limit (%d) reached — press Enter to continue, or type a message", maxTurns)))
		m.refreshViewport()
		m.save()
	case stopMsg:
		if msg.note != "" {
			m.appendBlock(dimStyle.Render(msg.note))
			m.refreshViewport()
		}
		m.turnEnd(false)
		cmds = append(cmds, m.zenUsageCmd())
	}

	// Forward to textarea. Only forward non-key messages to the viewport —
	// otherwise arrow keys (Up/Down) used for cursor movement in the textarea
	// also scroll the viewport, causing it to jump around while typing. Mouse
	// events (scroll) go to the viewport so the user can scroll history.
	var cmd tea.Cmd
	m.ta, cmd = m.ta.Update(msg)
	cmds = append(cmds, cmd)
	if m.ta.Height() != m.inputTextareaHeight() {
		m.resize()
	}

	// Sanitize the textarea on mouse events: a stray SGR mouse report can leak
	// into the focused input (bubbletea sometimes blocks on the report's bytes
	// until they land as typed chars). Strip the leaked junk so the user
	// doesn't have to backspace over it. SetValue resets the cursor to 0,
	// which is fine — a mouse event never moves the textarea cursor anyway.
	if _, ok := msg.(tea.MouseMsg); ok {
		if m.ta.Value() != "" && straySeq.MatchString(m.ta.Value()) {
			m.ta.SetValue(straySeq.ReplaceAllString(m.ta.Value(), ""))
		}
	}
	if _, ok := msg.(tea.KeyMsg); !ok {
		m.viewport, cmd = m.viewport.Update(msg)
		cmds = append(cmds, cmd)
	}
	return m, tea.Batch(cmds...)
}

func (m *model) resize() {
	// Capture this before changing the height. Shrinking the viewport for the
	// thinking banner can make AtBottom report false even when the user was
	// following the latest output, which would leave the last line underneath
	// the banner.
	atBottom := m.viewport.AtBottom()
	m.viewport.Width = m.width
	m.ta.SetWidth(m.width)
	m.ta.SetHeight(m.inputTextareaHeight())
	extra := 0
	if m.thinking {
		extra = 1
	}
	inputHeight := m.ta.Height() + 1 // divider plus textarea
	m.viewport.Height = max(1, m.height-m.statusBarHeight()-inputHeight-extra)
	m.setViewportContent(atBottom)
}

// inputTextareaHeight keeps the whole multiline prompt visible instead of
// making the textarea scroll after its initial three lines.
func (m *model) inputTextareaHeight() int {
	return max(3, m.ta.LineCount())
}

func (m *model) appendBlock(s string) {
	m.blocks = append(m.blocks, s)
	// Anything landing in the transcript supersedes a pending model-switch
	// note, so the next switch starts a fresh line again.
	m.modelNote = false
}

// rebuildBlocks re-renders the viewport from conversation messages, skipping
// any whose history render is empty (the system prompt at index 0 has no
// display representation) and appending extra blocks (e.g. the rewind banner)
// after. Used by every path that reconstructs the transcript from history:
// session resume, /compact, and rewind.
func (m *model) rebuildBlocks(msgs []Message, extra ...string) {
	m.blocks = nil
	for _, msg := range msgs {
		if b := renderHistoryBlock(msg); b != "" {
			m.blocks = append(m.blocks, b)
		}
	}
	m.blocks = append(m.blocks, extra...)
}

// clearThinking hides the marquee and resets its buffer.
func (m *model) clearThinking() {
	if m.thinking {
		m.thinking = false
		m.thinkBuf = ""
		m.resize()
	}
}

// idle returns the model to a non-busy state, clearing the cancel func for
// the finished turn. m.err is left untouched so View can show "last turn
// errored" until the next turn begins.
func (m *model) idle() {
	m.busy = false
	m.cancel = nil
	m.runIcon = -1
	m.runName, m.runArgs = "", ""
	m.clearThinking()
	// A tool run during the turn may have checked out another branch;
	// re-resolve here so the status bar picks it up. statusBar() renders on
	// every frame, so it reads the cached m.branch instead of spawning git.
	m.branch = gitBranch(m.cwd)
	m.lastActivity = time.Now()
}

// save persists the current conversation and session totals. Called at turn
// end (done/stop/err) and on submit.
func (m *model) save() {
	saveSession(m.cwd, m.conv, m.total, m.llm.SessionID)
}

// turnEnd runs the common end-of-turn sequence: settle out of busy, clear (or
// keep) the error state, persist the session, and flush queued steering.
// keepErr=true leaves m.err set so View keeps showing the last error state
// (only the errMsg handler wants that); the done/stop/compact handlers clear
// it so the next turn starts clean.
func (m *model) turnEnd(keepErr bool) {
	m.idle()
	if !keepErr {
		m.err = ""
	}
	m.save()
	m.flushSteering()
}

// flushSteering submits the first queued steering message as a new turn, if
// any. Called when the current turn ends (done or stopped) so the user's
// queued input gets injected into the conversation.
func (m *model) flushSteering() {
	if len(m.steering) == 0 {
		return
	}
	input := m.steering[0]
	m.steering = m.steering[1:]
	m.submit(input)
}

// tabComplete tries to complete the word before the cursor against files in cwd.
// If one match, completes fully; if multiple, completes the longest common prefix.
func (m *model) tabComplete() {
	val := m.ta.Value()
	line := m.ta.Line()
	li := m.ta.LineInfo()
	lines := strings.Split(val, "\n")
	if line >= len(lines) {
		return
	}
	curLine := lines[line]
	curRunes := []rune(curLine)
	offset := li.CharOffset // character offset, so index into runes not bytes
	if offset > len(curRunes) {
		offset = len(curRunes)
	}

	// Find the word before the cursor: walk backwards to a space or line start.
	wordStart := offset
	for wordStart > 0 && curRunes[wordStart-1] != ' ' {
		wordStart--
	}
	prefix := string(curRunes[wordStart:offset])
	if prefix == "" {
		return
	}

	// Glob for matches. A leading ~ expands to the home directory, and
	// completions come back in tilde form so the LLM keeps ~ paths.
	var home string
	globPrefix := prefix
	if strings.HasPrefix(prefix, "~") {
		h, err := os.UserHomeDir()
		if err != nil {
			return
		}
		home = h
		globPrefix = expandPath(prefix)
	}
	pattern := globPrefix + "*"
	if !filepath.IsAbs(pattern) {
		pattern = filepath.Join(m.cwd, pattern)
	}
	matches, err := filepath.Glob(pattern)
	if err != nil {
		return
	}

	// Filter out the cwd itself and make paths relative (or tilde-form).
	type cand struct {
		text string // completion text
		path string // absolute path, for stat
	}
	var cands []cand
	for _, match := range matches {
		var text string
		if home != "" {
			if match != home && !strings.HasPrefix(match, home+"/") {
				continue // e.g. glob of ~* matching a sibling like /Users/xander2
			}
			text = "~" + strings.TrimPrefix(match, home)
		} else {
			r, err := filepath.Rel(m.cwd, match)
			if err != nil || r == "." {
				continue
			}
			text = r
		}
		cands = append(cands, cand{text, match})
	}

	if len(cands) == 0 {
		return
	}

	var completion string
	if len(cands) == 1 {
		completion = cands[0].text
		// Append slash for directories.
		if info, err := os.Stat(cands[0].path); err == nil && info.IsDir() {
			completion += "/"
		}
	} else {
		// Complete to longest common prefix.
		completion = cands[0].text
		for _, c := range cands[1:] {
			for !strings.HasPrefix(c.text, completion) {
				completion = completion[:len(completion)-1]
			}
		}
		// If the common prefix is a directory, append /.
		p := expandPath(completion)
		if !filepath.IsAbs(p) {
			p = filepath.Join(m.cwd, p)
		}
		if info, err := os.Stat(p); err == nil && info.IsDir() {
			completion += "/"
		}
	}

	// Space after the completion only when it resolves to an existing file.
	// Ambiguous partials (common prefix of several matches) keep the cursor
	// tight so typing continues the path.
	tail := ""
	p := expandPath(completion)
	if !filepath.IsAbs(p) {
		p = filepath.Join(m.cwd, p)
	}
	if info, err := os.Stat(p); err == nil && !info.IsDir() {
		tail = " "
	}

	// Rebuild the line with the completion inserted. Directories end in /
	// and keep the cursor tight against it — a space would just get in the
	// way of continuing down the path.
	newLine := string(curRunes[:wordStart]) + completion + tail + string(curRunes[offset:])
	lines[line] = newLine
	newVal := strings.Join(lines, "\n")
	newOffset := wordStart + utf8.RuneCountInString(completion) + utf8.RuneCountInString(tail)

	// Set the value and reposition the cursor.
	m.ta.SetValue(newVal)
	m.ta.CursorStart()
	for i := 0; i < line; i++ {
		m.ta.CursorDown()
	}
	m.ta.SetCursor(newOffset)
}

// cyclePreset rotates the model/preset selection and shows a note in the
// transcript so the switch is visible. Consecutive switches with no message
// in between rewrite the previous note in place (single line) instead of
// stacking one block per switch. No-op with fewer than two presets. Returns
// a quota-refresh command for Zen presets (nil otherwise).
func (m *model) cyclePreset(delta int) tea.Cmd {
	before := m.llm.ModelLabel()
	m.llm.cyclePreset(delta)
	after := m.llm.ModelLabel()
	if after == before {
		return nil // no change (single preset)
	}
	if m.modelNote && len(m.blocks) > 0 {
		m.blocks[len(m.blocks)-1] = dimStyle.Render("↻ " + after)
	} else {
		m.appendBlock(dimStyle.Render("↻ " + after))
	}
	m.modelNote = true
	m.refreshViewport()
	if !m.llm.IsZenGo() {
		m.zen = nil
		return nil
	}
	return m.zenUsageCmd()
}

// runCommand dispatches "/" slash commands typed in the textarea. They never
// reach the LLM; unknown commands show an error, /help lists them.
func (m *model) runCommand(input string) {
	fields := strings.Fields(input)
	cmd := fields[0]
	switch cmd {
	case "/compact":
		m.runCompact()
	case "/help":
		m.appendBlock(userStyle.Render("● you") + "\n" + input)
		m.appendBlock(dimStyle.Render(`commands:
  /compact  summarize older conversation, keep recent turns verbatim
  /help     show this help`))
		m.refreshViewportBottom()
	default:
		m.appendBlock(userStyle.Render("● you") + "\n" + input)
		m.appendBlock(errStyle.Render("unknown command " + cmd + " — try /help"))
		m.refreshViewportBottom()
	}
}

// runCompact starts a compaction turn: busy + goroutine, like submit. The
// goroutine rebuilds the conversation and sends compactDoneMsg.
func (m *model) runCompact() {
	m.busy = true
	m.err = ""
	m.appendBlock(userStyle.Render("● you") + "\n/compact")
	m.refreshViewportBottom()

	ctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel
	go runCompact(func(msg any) { prog.Send(msg) }, m.llm, m.conv, ctx)
}

// resetSession deletes the persisted session file in the XDG state home and
// clears all conversation history and rendered blocks, keeping only the system
// prompt.
func (m *model) resetSession() {
	os.Remove(sessionPath(m.cwd))
	m.llm.SessionID = newSessionID()
	*m.conv = (*m.conv)[:1]
	m.total = nil
	m.blocks = nil
	m.steering = nil
	// A fresh session starts fresh: don't carry the pre-reset idle gap into the
	// next prompt's gap note.
	m.lastActivity = time.Now()
	m.refreshViewport()
}

func (m *model) refreshViewport() {
	// Follow the bottom only if the user is already there; otherwise keep
	// their scroll position so streaming updates (thinking deltas, tool
	// results) don't yank them back down while reading history.
	m.setViewportContent(m.viewport.AtBottom())
}

// refreshViewportBottom re-renders and always jumps to the bottom. Used when
// a new turn starts so the fresh prompt is visible regardless of scroll pos.
func (m *model) refreshViewportBottom() {
	m.setViewportContent(true)
}

// stripHidden strips SGR mouse sequences that occasionally leak into the
// rendered content. On scroll, a mouse event's ESC is consumed by the viewport
// but the trailing `[<x;y;MM` bytes can survive into the block text and show
// up as junk in the viewport. Low-effort filter; the root cause is bubbling via
// the viewport/textarea key routing and isn't worth chasing here.
var straySeq = regexp.MustCompile(`\[\<[0-9;]+[mM]`)

func (m *model) setViewportContent(gotoBottom bool) {
	// Pre-wrap content to the viewport width. The viewport's own rendering
	// applies lipgloss Width+MaxWidth, which wraps long lines for *height
	// counting* while truncating them for display — so its scroll math (based
	// on unwrapped logical lines) underestimates visible height and GotoBottom
	// leaves the last few lines clipped behind the status bar/textarea. Wrapping
	// first makes logical lines == visual lines, keeping the math honest.
	content := ansi.Wrap(strings.Join(m.blocks, "\n\n"), m.viewport.Width, "")
	m.viewport.SetContent(content)
	if gotoBottom {
		m.viewport.GotoBottom()
	}
}

// submit starts an agent turn. It's a pointer receiver so it can mutate m
// in place; this is safe because Update holds an addressable local m and
// returns it immediately after, so the mutations propagate back to the
// framework. The same goes for the other pointer-receiver helpers below.
func (m *model) submitContinuation() {
	m.ta.Reset()
	m.submit("Continue.")
}

func (m *model) submit(input string) {
	m.turnLimit = false
	m.busy = true
	m.err = ""
	// If the session sat idle long enough that the model's earlier view of the
	// tree is likely stale, say so as a synthetic user message right before the
	// real prompt (strongest position the model will actually weight). It's
	// stored in history and rendered as a dim status line, not a user turn.
	// A cleared session (Ctrl+L) has only the system prompt left, so there's
	// nothing to be stale — no note.
	if note := gapNote(m.lastActivity, time.Now()); note != "" && len(*m.conv) > 1 {
		*m.conv = append(*m.conv, Message{Role: "user", Content: note})
		m.appendBlock(renderGapNote(note))
	}
	m.lastActivity = time.Now()
	*m.conv = append(*m.conv, Message{Role: "user", Content: input})
	m.save()
	m.appendBlock(userStyle.Render("● you") + "\n" + input)
	m.refreshViewportBottom()

	// Launch the agent turn in a goroutine, streaming progress back via msgs.
	ctx, cancel := context.WithCancel(context.Background())
	m.cancel = cancel
	go runAgent(func(msg any) { prog.Send(msg) }, m.llm, m.conv, m.cwd, ctx)
}

var prog *tea.Program

const maxTurns = 50
const maxResultLines = 10 // cap tool result display in the viewport

// runIconFrames is the animated icon shown next to a tool line while it runs;
// on completion the line's icon becomes the static done frame (full block).
// 120ms per frame keeps the tick cheap and the animation visible.
var runIconFrames = []string{"⣀", "⣄", "⣤", "⣦", "⣶", "⣷", "⣿", "⣷", "⣶", "⣦", "⣤", "⣄"}

// runIconTick advances the running tool line's icon one frame, if any.
func (m *model) runIconTick() tea.Cmd {
	if m.runIcon < 0 {
		return nil
	}
	return tea.Tick(120*time.Millisecond, func(time.Time) tea.Msg { return runIconTickMsg{} })
}

// renderRunIcon returns the current tool-run icon, or the static done icon
// when no tool is running.
func renderRunIcon(run bool, frame int) string {
	if run {
		return runIconFrames[frame%len(runIconFrames)]
	}
	return "✓"
}

// runAgent loops: ask the LLM, execute any tool calls, repeat until the LLM
// replies with plain text and no tool calls. Caps at maxTurns iterations.
// Runs on a goroutine; safe because the `busy` flag serializes turns (the
// TUI won't submit another while one is in flight). The session is saved by
// the TUI when the turn ends (doneMsg/stopMsg/errMsg handlers) — mid-turn
// state isn't worth persisting since a half-executed tool loop can't be
// resumed anyway (trimForResume drops it).
func runAgent(send func(any), llm *LLMClient, conv *[]Message, cwd string, ctx context.Context) {
	for i := 0; i < maxTurns; i++ {
		// Re-read AGENTS.md files each turn so edits mid-session take effect.
		if ac := loadAgentsContext(cwd); ac != "" {
			(*conv)[0] = Message{Role: "system", Content: systemPrompt(cwd, ac)}
		}
		resp, u, err := llm.CompleteStream(ctx, *conv, func(reasoning string) {
			send(thinkingDeltaMsg{text: reasoning})
		})
		if err != nil {
			if ctx.Err() != nil {
				noteInterruption(conv)
				send(stopMsg{note: "generation interrupted by user"})
				return
			}
			send(errMsg{err})
			return
		}
		send(thinkingEndMsg{})
		if u != nil {
			send(usageMsg{usage: u})
		}
		*conv = append(*conv, resp)

		if resp.Content != "" {
			send(assistantMsg{resp.Content})
		}
		if len(resp.ToolCalls) == 0 {
			send(doneMsg{})
			return
		}

		for _, tc := range resp.ToolCalls {
			// Stop before running more tools if the user cancelled.
			if ctx.Err() != nil {
				noteInterruption(conv)
				send(stopMsg{note: "generation interrupted by user"})
				return
			}
			send(toolStartMsg{name: tc.Function.Name, args: tc.Function.Arguments})
			result := runTool(ctx, tc.Function.Name, tc.Function.Arguments)
			send(toolDoneMsg{name: tc.Function.Name, args: tc.Function.Arguments})
			send(toolResultMsg{name: tc.Function.Name, args: tc.Function.Arguments, result: result})
			*conv = append(*conv, Message{
				Role:       "tool",
				ToolCallID: tc.ID,
				Content:    result,
			})
		}
	}
	send(turnLimitMsg{})
}

// noteInterruption trims any incomplete trailing tool-call sequence from the
// conversation and appends a note so the model understands why the turn was
// cut off when the session resumes.
func noteInterruption(conv *[]Message) {
	if len(*conv) > 1 {
		*conv = append((*conv)[:1:1], trimForResume((*conv)[1:])...)
	}
	*conv = append(*conv, Message{
		Role:    "user",
		Content: "[Generation was interrupted by the user. The previous turn was cut off before completion.]",
	})
}

func (m *model) statusBarHeight() int {
	return strings.Count(m.statusBar(), "\n") + 1
}

func (m *model) statusBar() string {
	// "do" prefix is animated (spinner) and colored based on state.
	var prefix string
	switch {
	case m.busy:
		prefix = lipgloss.NewStyle().Foreground(lipgloss.Color("36")).Render(m.spinner.View() + "doing")
	case m.err != "":
		prefix = errStyle.Render("do")
	default:
		prefix = dimStyle.Render("do")
	}
	prefix += dimStyle.Render(" " + version)

	// Status bar across the top: [do] - path (git-branch) - model
	rest := " - " + m.cwd
	if m.branch != "" {
		rest += " (" + m.branch + ")"
	}
	rest += " - " + m.llm.ModelLabel()
	// cost is a session sum; ctx is the current conversation size (full
	// rationale in README, "The status bar shows two metrics").
	if m.total != nil && m.total.Cost > 0 {
		rest += " - " + formatCost(m.total.Cost)
	}
	if len(*m.conv) > 1 {
		rest += fmt.Sprintf(" - %s ctx", comma(estimateConvTokens(*m.conv)))
	}
	// OpenCode Zen quota (rolling/weekly/monthly percent used), after ctx.
	if m.llm.IsZenGo() && m.zen != nil {
		rest += " - " + m.zen.Label()
	}
	if len(m.steering) > 0 {
		rest += steerStyle.Render(fmt.Sprintf(" - %d queued", len(m.steering)))
	}
	rest += m.rewindLabel()

	// Wrap the complete, ANSI-styled line explicitly. lipgloss Width alone
	// doesn't reliably wrap long unbroken model names, and leaving this to the
	// renderer lets the status bar overflow at narrow terminal widths.
	width := m.width
	if width < 1 {
		width = 1
	}
	return ansi.Wrap(prefix+dimStyle.Render(rest), width, "")
}

func (m model) View() string {
	status := m.statusBar()

	var b strings.Builder
	b.WriteString(status)
	b.WriteString("\n")
	b.WriteString(m.viewport.View())
	b.WriteString("\n")
	if m.thinking {
		b.WriteString(m.renderMarquee())
		b.WriteString("\n")
	}
	b.WriteString(lipgloss.NewStyle().
		BorderTop(true).
		BorderStyle(lipgloss.NormalBorder()).
		BorderForeground(lipgloss.Color("241")).
		Width(m.width).
		Render(m.ta.View()))
	return b.String()
}

// renderMarquee renders the single-line thinking marquee: a spinner-prefixed
// label followed by a tail window of the reasoning text. As new tokens
// stream in and the buffer grows past the window width, the view shifts left
// to keep the most recent text visible — like tail -f, not a fixed-speed
// ticker.
func (m model) renderMarquee() string {
	label := lipgloss.NewStyle().Foreground(lipgloss.Color("183")).Italic(true).Render(
		m.spinner.View() + "thinking ")
	labelW := lipgloss.Width(label)
	windowW := m.width - labelW
	if windowW < 1 {
		windowW = 1
	}

	// Collapse newlines/tabs so reasoning stays on one line.
	text := strings.ReplaceAll(m.thinkBuf, "\n", " ")
	text = strings.ReplaceAll(text, "\t", " ")

	r := []rune(text)
	if len(r) > windowW {
		text = string(r[len(r)-windowW:])
	}

	textStyle := lipgloss.NewStyle().Foreground(lipgloss.Color("241")).Italic(true)
	return label + textStyle.Render(text)
}

// windowTitle returns "do - <basename> (<git branch>)" for the terminal
// window title. The git branch part is omitted when not in a repo.
func windowTitle(cwd string) string {
	title := "do - " + filepath.Base(cwd)
	if br := gitBranch(cwd); br != "" {
		title += " (" + br + ")"
	}
	return title
}

// gitBranch returns the current git branch name, or "" if not in a repo.
func gitBranch(cwd string) string {
	cmd := exec.Command("git", "-C", cwd, "symbolic-ref", "--short", "HEAD")
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func indent(s string) string {
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = "  " + l
	}
	return strings.Join(lines, "\n")
}

// formatCost renders a USD amount compactly: two decimals for >= $0.01
// (cents), four for sub-cent amounts so small bills stay legible.
func formatCost(c float64) string {
	if c >= 0.01 {
		return fmt.Sprintf("$%.2f", c)
	}
	return fmt.Sprintf("$%.4f", c)
}

// comma formats an integer with comma separators (e.g. 21970 → "21,970").
func comma(n int) string {
	s := strconv.Itoa(n)
	neg := false
	if strings.HasPrefix(s, "-") {
		neg = true
		s = s[1:]
	}
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteByte(byte(c))
	}
	if neg {
		b.WriteByte('-')
	}
	return b.String()
}

// maxArgChars caps tool arguments shown inline in the display.
const maxArgChars = 200

// Truncation helpers. There are exactly two: truncate (rune-based) and
// truncateLines (line-based). Everything else delegates to truncate.

// truncatedSuffix marks content cut short by truncate and truncateLines.
const truncatedSuffix = "...[truncated]"

// truncate cuts s to at most n runes, appending truncatedSuffix when
// characters were dropped.
func truncate(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n]) + truncatedSuffix
}

// truncateOneLine flattens s onto a single line (tool arguments are shown
// inline) and caps it at maxArgChars runes.
func truncateOneLine(s string) string {
	return truncate(strings.ReplaceAll(s, "\n", " "), maxArgChars)
}

// truncateLines truncates s to at most n lines, appending a truncation
// indicator if lines were cut. Used for display only (e.g. read_file output).
func truncateLines(s string, n int) string {
	lines := strings.Split(s, "\n")
	if len(lines) <= n {
		return s
	}
	return strings.Join(lines[:n], "\n") + "\n" + truncatedSuffix
}

// renderHistoryBlock renders a stored message for display when resuming a
// session. Tool messages are shown as results; assistant messages with tool
// calls show the call and its result (if any follows).
func renderHistoryBlock(msg Message) string {
	switch msg.Role {
	case "user":
		if strings.HasPrefix(msg.Content, gapNotePrefix) {
			return renderGapNote(msg.Content)
		}
		if strings.HasPrefix(msg.Content, compactMarker) {
			body := strings.TrimPrefix(msg.Content, compactMarker)
			return dimStyle.Render("↳ compacted") + "\n" + resultStyle.Render(strings.TrimSpace(body))
		}
		return userStyle.Render("● you") + "\n" + msg.Content
	case "assistant":
		s := assistantStyle.Render("● assistant")
		if msg.Content != "" {
			s += "\n" + renderMarkdown(msg.Content)
		}
		for _, tc := range msg.ToolCalls {
			s += "\n" + toolStyle.Render("✓ "+tc.Function.Name+" ") + dimStyle.Render(truncateOneLine(tc.Function.Arguments))
		}
		return s
	case "tool":
		return resultStyle.Render(indent(truncateLines(msg.Content, maxResultLines)))
	default:
		return ""
	}
}

// renderGapNote draws the synthetic long-pause note (see gapNote in
// session.go) as a dim status line. The conversation still carries the note
// verbatim for the model; only the transcript presentation differs.
func renderGapNote(content string) string {
	body := strings.TrimSuffix(strings.TrimPrefix(content, "["), "]")
	return dimStyle.Render("⏳ " + body)
}

func main() {
	flag.Usage = func() {
		out := flag.CommandLine.Output()
		fmt.Fprintf(out, "Usage: %s [flags] [prompt]\n\n", os.Args[0])
		fmt.Fprintf(out, "Run an interactive agent, or pass a prompt for non-interactive mode.\n\n")
		fmt.Fprintf(out, "Subcommands:\n")
		fmt.Fprintf(out, "  version  print the build version\n")
		fmt.Fprintf(out, "  update   check for and install the latest release\n\n")
		fmt.Fprintf(out, "Flags:\n")
		flag.PrintDefaults()
		fmt.Fprintf(out, "\nConfig:\n")
		fmt.Fprintf(out, "  $XDG_CONFIG_HOME/do/config.json  list of presets: {name, base_url, api_key, model} (default ~/.config/do/config.json)\n")
		fmt.Fprintf(out, "\nKeys:\n")
		fmt.Fprintf(out, "  Tab             complete file path\n")
		fmt.Fprintf(out, "  Opt+← / Opt+→   cycle model presets\n")
	}
	flag.BoolVar(&ephemeral, "ephemeral", false, "don't read or write the session file")
	flag.BoolVar(&ephemeral, "e", false, "shorthand for --ephemeral")
	flag.Parse()

	args := flag.Args()
	if len(args) > 0 {
		// version/update are subcommands only for a bare single word; with a
		// real prompt ("update the readme") we must not hijack it.
		if len(args) == 1 {
			switch args[0] {
			case "version":
				printVersion()
				return
			case "update":
				runUpdateCLI()
				return
			}
		}
		runCLI(strings.Join(args, " "))
		return
	}
	prog = tea.NewProgram(initialModel(), tea.WithAltScreen(), tea.WithMouseCellMotion())
	if _, err := prog.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

// runCLI runs a single prompt in non-interactive mode: prints styled output to
// stdout (no alt screen), using the same agent loop and session persistence as
// the TUI. The session is saved on exit so it can be resumed later.
func runCLI(prompt string) {
	cwd, _ := os.Getwd()
	llm := newLLMClient()
	llm.SessionID = newSessionID()
	msgs := []Message{{Role: "system", Content: systemPrompt(cwd, loadAgentsContext(cwd))}}
	var totalUsage *Usage // session-wide totals (tokens + cost)
	last := time.Now()    // last activity; replaced by the session mtime on resume

	if !ephemeral {
		if prior, total, sessionID := loadSession(cwd); len(prior) > 0 {
			msgs = append(msgs, prior...)
			totalUsage = total
			if sessionID != "" {
				llm.SessionID = sessionID
			}
			if _, mod, ok := sessionAge(cwd); ok {
				last = mod
			}
		}
	}

	// Same long-pause note the TUI injects (see gapNote), printed so CLI output
	// explains why the model suddenly re-reads things it already knew.
	if note := gapNote(last, time.Now()); note != "" {
		msgs = append(msgs, Message{Role: "user", Content: note})
		fmt.Println(renderGapNote(note))
	}

	msgs = append(msgs, Message{Role: "user", Content: prompt})
	saveSession(cwd, &msgs, totalUsage, llm.SessionID)

	fmt.Println(dimStyle.Render("using model " + llm.Model))

	send := func(msg any) {
		switch v := msg.(type) {
		case assistantMsg:
			if v.text != "" {
				fmt.Println(assistantStyle.Render("● assistant"))
				fmt.Println(renderMarkdown(v.text))
				fmt.Println()
			}
		case toolStartMsg:
			fmt.Println(toolStyle.Render("⣿ "+v.name+" ") + dimStyle.Render(truncateOneLine(v.args)))
		case toolResultMsg:
			fmt.Println(resultStyle.Render(indent(truncateLines(v.result, maxResultLines))))
			fmt.Println()
		case usageMsg:
			totalUsage = addUsage(totalUsage, v.usage)
		case errMsg:
			fmt.Fprintln(os.Stderr, errStyle.Render("error: "+v.err.Error()))
		case doneMsg, stopMsg:
			// turn complete
		case thinkingDeltaMsg, thinkingEndMsg:
			// reasoning marquee is TUI-only; ignore in CLI mode
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Ctrl+C stops the agent; a second Ctrl+C exits immediately.
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	runAgent(send, llm, &msgs, cwd, ctx)

	if !ephemeral {
		saveSession(cwd, &msgs, totalUsage, llm.SessionID)
	}

	// Same two metrics as the TUI status bar (see README "The status bar
	// shows two metrics"): cost is the session sum, ctx the conversation size.
	var parts []string
	if totalUsage != nil && totalUsage.Cost > 0 {
		parts = append(parts, formatCost(totalUsage.Cost))
	}
	parts = append(parts, fmt.Sprintf("%s ctx", comma(estimateConvTokens(msgs))))
	fmt.Fprintln(os.Stderr, dimStyle.Render(strings.Join(parts, " · ")))
}
