# do

A super-minimal terminal coding agent built with Go + [Bubble Tea](https://github.com/charmbracelet/bubbletea).

![](do.webp)

~1,300 loc, ~10mb binary, <200tok system prompt, runs on a potato and looks good doing it.

Four tools, that's it:

- `read_file(path, start_line?, end_line?)`
- `edit_file(path, old_string, new_string)`
- `write_file(path, content)`
- `shell(command)`

Talks to any OpenAI-compatible chat completions endpoint (OpenAI, OpenRouter, Ollama, Z.ai, ...).

## Should I Use This?

Honestly, probably not. What you _should_ do is vibe code your own harness that does exactly what you need it to do and nothing more. Feel free to point your agent at this repo to get it started.

## Install

```sh
curl -fsSL https://git.standke.dev/xanderstrike/do/raw/branch/main/install.sh | sh
```

Installs the latest release as `doit` in `~/.local/bin`. Run it again to upgrade.

## Build

```sh
go build -o do
```

## Configure

Model config lives in `~/.config/do/config.json` (or `$XDG_CONFIG_HOME/do/config.json`):

```json
{
  "base_url": "https://api.deepseek.com",
  "api_key": "${DEEPSEEK_API_KEY}",
  "model": "deepseek-v4-flash"
}
```

Omit a field to fall back to the default (`https://api.openai.com/v1`, `gpt-4o`).
`${VAR}` values are expanded from the environment, so keys can stay in your
shell env while the rest of the config sits in the file. The `DO_BASE_URL`,
`DO_API_KEY`, and `DO_MODEL` env vars override the file — handy for pointing at
a local server (`http://localhost:11434/v1` for Ollama, `http://localhost:1234/v1`
for LM Studio) or switching providers on the fly.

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
file per working directory) and resume on next launch in that directory. Delete
the matching file to start fresh.

## Layout

```
┌─ status bar (do - path (branch) - model - token usage)
├─ viewport (conversation: you / assistant / tool calls / results)
├─ divider
└─ textarea input
```
