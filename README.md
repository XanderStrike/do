# do

A super-minimal terminal coding agent built with Go + [Bubble Tea](https://github.com/charmbracelet/bubbletea).

![](do.webp)

~2,700 loc, ~10mb binary, <200tok system prompt, runs on a potato and looks good doing it.

Four tools, that's it:

- `read_file(path, start_line?, end_line?)`
- `edit_file(path, old_string, new_string)`
- `write_file(path, content)`
- `shell(command)`

Talks to any OpenAI-compatible chat completions endpoint (OpenAI, OpenRouter,
Ollama, Z.ai, OpenCode Go, ...).

## Should I Use This?

Honestly, probably not. What you _should_ do is vibe code your own harness that does exactly what you need it to do and nothing more. Feel free to point your agent at this repo to get it started.

## Install

```sh
curl -fsSL https://git.standke.dev/xanderstrike/do/raw/branch/main/install.sh | sh
```

Installs the latest release as `doit` in `~/.local/bin`. Run it again to upgrade.
If no config file exists, it'll ask for your url/model/key
and write `~/.config/do/config.json` for you.

If you're not on my network and therefore don't have access to git.standke.dev then uh, you'll just have to build it yourself.

## Build

```sh
go build -o do
```

## Update

`do` self-updates. On TUI launch it checks for a newer release (at most once
every 24 hours, tracked in `~/.local/state/do/update-check`) and atomically
replaces the running binary if one exists. You can also trigger it manually:

```sh
do update
do version
```

Local dev builds (`go build -o do`) are versioned "dev" and skip self-update —
re-run the install script for those. Symlinked installs (e.g. `doit` →
a source-checkout binary) are also skipped entirely: the symlink target is
treated as locally managed, so self-update never touches it.

## Configure

Model config lives in `~/.config/do/config.json` (or `$XDG_CONFIG_HOME/do/config.json`)
as a list of presets you can cycle through with **Opt+← / Opt+→** in the TUI
(Tab is file-path completion):

```json
{
  "presets": [
    {
      "name": "deepseek",
      "base_url": "https://api.deepseek.com",
      "api_key": "${DEEPSEEK_API_KEY}",
      "model": "deepseek-v4-flash"
    },
    {
      "name": "z.ai",
      "base_url": "https://api.z.ai/api/paas/v4",
      "api_key": "${ZAI_API_KEY}",
      "model": "glm-5.2"
    }
  ]
}
```

Each preset needs an OpenAI-compatible `base_url` and a `model`; `api_key`
may be empty for keyless local servers. `name` is optional (shown in the
status bar and on switch). `${VAR}` values are expanded from the environment,
so keys can stay in your shell env.

### OpenCode Go

OpenCode Go uses the OpenAI-compatible chat-completions endpoint. Get an API key
from [OpenCode authentication](https://opencode.ai/auth), export it as
`OPENCODE_API_KEY`, and use this base URL:

```json
{
  "name": "OpenCode Go - Kimi K3",
  "base_url": "https://opencode.ai/zen/go/v1",
  "api_key": "${OPENCODE_API_KEY}",
  "model": "kimi-k3"
}
```

The supported chat-completions model IDs are `glm-5.3-flash`, `glm-5.3`,
`glm-5.2`, `glm-5.1`, `kimi-k3`, `kimi-k2.7-code`, `kimi-k2.6`, `longcat-2.0`,
`deepseek-v4-pro`, `deepseek-v4-flash`, `deepseek-v4-flash-vision-exp`,
`mimo-v2.5`, `mimo-v2.5-pro`, `hy4-preview`, `hy3`, and `omen-alpha`.

Models served over the Responses API (`/responses`) — `gpt-5.6-luna`,
`muse-spark-1.3-contributor`, `muse-spark-1.2-contributor` — need an `api`
field on the preset to select the protocol (default is `"chat"`):

```json
{
  "name": "OpenCode Go - GPT 5.6 Luna",
  "base_url": "https://opencode.ai/zen/go/v1",
  "api_key": "${OPENCODE_API_KEY}",
  "model": "gpt-5.6-luna",
  "api": "responses"
}
```

The protocol applies to every request (tool calls, /compact) and carries no
per-conversation state beyond what do already stores, so `gpt-5.6-luna` works
like any other preset.

`do` sends its own user agent and a stable `x-opencode-session` header for each
persisted working-directory conversation, allowing OpenCode Go to optimize
routing and prompt caching.

The active preset persists to the XDG state home and is restored on next
launch.

## AGENTS.md

Every AGENTS.md up the file tree gets loaded. This is the primary way to configure the agent. 

Rather than building plugins or extensions or prompt templates, write scripts and markdown files and mention them in `~/AGENTS.md` or `~/project/AGENTS.md`.

### CLI mode

Pass a prompt as arguments to run a single turn without launching the TUI:

```sh
./do fix the typo in main.go
```

Output goes to stdout with the same styling. The session is saved just like interactive mode, so you can resume it later with `./do` or subsequent CLI mode runs.

### Session

Sessions auto-save to the XDG state home (default `~/.local/state/do`, one
file per working directory) and resume on next launch in that directory. Each
session also stores its provider session ID. Delete the matching file to start
fresh.

When a session has been idle for more than 30 minutes (measured from the
session file's mtime, so it also works after a restart), the next prompt is
preceded by a synthetic note telling the model how long the gap was and that
its earlier view of the directory may be stale. It shows up in the transcript as
a dim `⏳ session resumed after …` line.

### Slash commands

Type `/` in the TUI to run a local command instead of prompting the model:

- `/compact` — keeps the most recent turns that fit within a token budget
  verbatim and replaces everything older with a structured LLM-generated
  summary (goal, progress, decisions, next steps, files touched), so long
  sessions stay workable. Loose, rudimentary take on pi's compaction.
- `/help` — list available commands.

### Rewind

While idle, **Option+↑** steps back to earlier user messages: the transcript
cuts at that point and the message loads into the input for editing. **Enter**
resends it — everything after that point is discarded — while **Option+↓**
steps forward again (past the newest turn, or **Esc**, cancels and restores
everything untouched). Handy for re-rolling a turn that went sideways.

macOS terminals need Option as Alt: Terminal.app → "Use Option as Meta Key",
iTerm2 → Left Option = "Esc+".


## Layout

```
┌─ status bar (do v0.9.1 - path (branch) - model - cost · ctx · go n/n/n%)
├─ viewport (conversation: you / assistant / tool calls / results)
├─ divider
└─ textarea input
```

The status bar shows two metrics with different meanings:

- **cost** — cumulative dollars spent across all requests this session
  (OpenRouter reports `usage.cost` per request; others don't, so it's absent
  there). Summing is correct here: each request's cost adds to the bill.
- **ctx** — estimated tokens of the *current conversation*, i.e. roughly what
  the next request will send. This is the number that tells you how full the
  model's context window is. (The session-summed token count would
  double-count the same history on every turn, since each request resends it.)
- **go** — OpenCode Zen quota (rolling / weekly / monthly percent used), shown
  only when the active preset's `base_url` is an OpenCode Zen Go endpoint.

The context estimate uses the same conservative chars/4 heuristic as
`/compact` and persists across session resumes.
