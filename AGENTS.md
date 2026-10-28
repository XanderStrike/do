# AGENTS.md

Guide for AI coding agents working on this repo.

## What this is

`do` is a minimal terminal coding agent built in Go
with [Bubble Tea](https://github.com/charmbracelet/bubbletea). It exposes four
tools (read_file, write_file, edit_file, shell) and drives any
OpenAI-compatible chat completions endpoint in an agentic loop.

## Build & run

```sh
go build -o do
./do                    # interactive TUI
./do fix the typo       # CLI mode: single prompt, no TUI
./do update             # self-update (also checks on TUI launch, max once/24h)
```

`update.go` embeds `version` at build time via `-ldflags "-X main.version=$TAG"`
(only the release workflow does this; local builds are "dev" and skip
self-update). Self-update also skips symlinked executables — the symlink target
(e.g. a source-checkout binary) is treated as locally managed.

Config via `~/.config/do/config.json` (or `$XDG_CONFIG_HOME/do/config.json`) as a
list of presets, cycled in the TUI with Opt+←/→:

```
{
  "presets": [
    {
      "name": "OpenCode Go",
      "base_url": "https://opencode.ai/zen/go/v1",
      "api_key": "${OPENCODE_API_KEY}",
      "model": "kimi-k3"
    }
  ]
}
```

`${VAR}` values expand from the environment, so keys can stay in the shell env.
The active preset persists to the XDG state home and restores on launch.
OpenCode Go chat-completions models use the IDs listed in README.md; `do` sends
an explicit user agent and a stable `x-opencode-session` header per persisted
conversation.

## Layout

| File      | Responsibility                                                       |
|-----------|----------------------------------------------------------------------|
| `main.go` | Bubble Tea TUI: viewport, textarea, spinner. The agent loop goroutine + system prompt. Also `runCLI` for non-interactive mode. |
| `llm.go`  | HTTP client for `/chat/completions` with tool calling and streaming. `LLMClient`, `Message`, `ToolCall` types. Loads model presets from `$XDG_CONFIG_HOME/do/config.json`; Opt+←/→ cycles them in the TUI. Sends provider attribution and OpenCode Go session headers. |
| `tools.go`| Tool JSON-schema definitions + `runTool` dispatch + `editFile` helper. |
| `session.go` | Session persistence: saves conversation to the XDG state home, auto-resumes, and injects a "session resumed after …" note when the previous turn was hours/days ago. |
| `rewind.go` | Rewind: opt+↑/↓ step back/forward between user messages; edit in the textarea, Enter resubmits and discards the tail, Esc cancels. |
| `compact.go` | `/compact` slash command: keeps the recent tail within a token budget, summarizes the older history with a no-tools LLM call (inspired by pi's compaction.ts, but rudimentary). |
| `update.go` | Self-update: embedded version, Gitea release check, atomic binary replacement. |

That's the whole codebase — seven files, ~2,700 LOC. Keep it minimal.

## Architecture

- The TUI (`model`) holds conversation history as a shared `*[]Message` so the
  agent goroutine can mutate it.
- `runAgent` (main.go) is the loop: call `LLMClient.CompleteStream` → if tool
  calls present, execute each via `runTool`, append tool results to history,
  repeat. When the LLM returns plain text with no tool calls, the turn is done.
- A package-level `prog *tea.Program` lets the goroutine send messages
  (`assistantMsg`, `toolStartMsg`, `toolResultMsg`, `usageMsg`, `errMsg`,
  `doneMsg`, `stopMsg`, `thinkingDeltaMsg`, `thinkingEndMsg`) back to the UI.
- `do` reads `AGENTS.md` files from cwd up to the filesystem root and injects
  them (root-first, cwd last) into the system prompt via `loadAgentsContext`.
  This file is both agent guidance and live context for the running agent.
- **CLI mode** (`runCLI` in main.go): when args are passed, `do` runs a single
  prompt without the TUI. It prints `using model <name>` for immediate feedback,
  then assistant output and tool activity to stdout. The prompt is not echoed
  back but is saved to the session. Ctrl+C stops the agent. The same `runAgent`
  loop and session persistence are used.

## Conventions

- **Minimalism is the point.** Don't add dependencies or abstractions unless
  they're clearly worth it. Seven files is the right number of files.
- **Error strings from tools are just strings.** `runTool` returns a string,
  not an error; error messages are prefixed with `"error:"` and fed back to
  the LLM as the tool result. Keep this pattern.
- **Tool results are truncated for display only.** The view caps results to
  `maxResultLines` (10) lines via `truncateLines` in main.go; the full result
  (subject only to the model cap below) still goes to the LLM and the
  session. `truncateOneLine` shortens tool-call args in the view header.
- **Tool results are capped for the model.** `shell` output and uncapped
  `read_file` calls are limited to `maxToolResultChars` (20k chars) in
  tools.go. Truncation uses `truncateHeadTail` — a head+tail window with an
  informative `...[truncated: N lines / M chars dropped]...` marker — and the
  full output is persisted to a temp file (`saveFullOutput`) with a hint
  appended so the model can inspect the dropped middle via targeted
  reads. `read_file` with explicit `start_line`/`end_line` ranges is never
  capped, since the range bounds it.
- **Assistant messages are rendered as markdown** through a package-level
  glamour renderer (`renderMarkdown` in main.go, theme picked from the
  terminal background via termenv). Word wrap is disabled there — the
  viewport's `ansi.Wrap` pass does the wrapping so resize still reflows.
- Styling uses lipgloss color codes: user=63, assistant=36, tool=220,
  result=245, dim=241, error=203.

## Known gotchas

- `truncate`/`truncateHeadTail` are rune-based but truncate at rune count, not
  display width — wide CJK/emoji characters will still overflow expected
  column boundaries.
- No tests exist yet. If you change logic, consider adding a test.
- The agent loop caps at `maxTurns` (50) tool-call iterations per turn to
  prevent runaway loops.
- `edit_file` rejects matches that aren't unique. This is intentional; don't
  relax it without reason.
- Esc stops generation when busy (mid-turn), or quits when idle. Ctrl+C always
  force-quits immediately.
- Long-pause notes (`gapNote` in session.go) use wall-clock time: `lastActivity`
  is set in `idle`/`submit`, and the fallback is the session file's mtime.
  Don't measure in-process gaps with a monotonic reading — on darwin that clock
  stops while the laptop sleeps.
- Thinking-mode models (DeepSeek/Kimi) reject a replayed conversation with a
  400 unless the assistant's `reasoning_content` is sent back verbatim once a
  tool call has occurred. `Message` carries `reasoning`/`reasoning_content`
  and both the chat and responses paths round-trip them (see llm.go). Don't
  drop them as "display-only".

## Things you might be asked to do

- Fix bugs (check the gotchas above).
- Add a tool (new entry in `tools()`, new case in `runTool`).
- Add a `/` command (dispatch in `runCommand` in main.go; keep the logic in its own file, like `compact.go`).
- Tweak the reasoning marquee / thinking display (touches `main.go` and `llm.go`).
- Add tests (currently none).
- Adjust the system prompt in `systemPrompt()` in main.go.

## When you make changes

1. `go build -o do` to confirm it compiles and replace the binary in the working directory.
2. `go vet ./...` for static checks.
3. Summarize what you changed briefly — that matches the style of this project.

**Commit regularly.** When you complete a discrete change (a bugfix, a new
feature, a doc update), commit it without asking — don't batch up unrelated
work into one giant commit. Keep commit messages short and descriptive.

## Cutting a release

Only do this when explicitly asked. The Gitea workflow (`.gitea/workflows/build.yml`)
triggers on pushing a `v*` tag. It cross-compiles binaries
(linux/arm64, linux/amd64, linux/riscv64, linux/loong64, darwin/arm64,
darwin/amd64, linux/arm-v7, linux/arm-v6) and creates a Gitea release with
them as assets.

```sh
git tag vX.Y.Z
git push origin vX.Y.Z
```

That's it — the workflow handles the rest.
