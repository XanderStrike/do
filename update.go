package main

// Self-update: embeds the release version at build time, checks the Gitea
// latest release, and atomically replaces the running binary. Mirrors
// install.sh (same API, same asset naming) so `do update` and the
// install-script upgrade path stay in sync.

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"time"
)

// version is the release tag (e.g. "v0.8.4"); "dev" for local builds. The
// release workflow injects it via -ldflags "-X main.version=$TAG".
var version = "dev"

const (
	updateRepo     = "xanderstrike/do"
	updateAPI      = "https://git.standke.dev/api/v1"
	updateDL       = "https://git.standke.dev"
	updatePeriod   = 24 * time.Hour // auto-check cadence
	updateStateKey = "update-check"
)

// updateCheckPath returns the timestamp file recording the last auto-check.
func updateCheckPath() string {
	return filepath.Join(stateDir(), updateStateKey)
}

// checkForUpdate returns the latest release tag if it's newer than the
// current build, else "". Skips dev builds — they were built from source and
// can't be meaningfully upgraded.
func checkForUpdate() (string, error) {
	if version == "dev" {
		return "", nil
	}
	latest, err := latestReleaseTag()
	if err != nil {
		return "", err
	}
	if compareVersions(latest, version) <= 0 {
		return "", nil
	}
	return latest, nil
}

// latestReleaseTag fetches the tag_name of the latest release from the Gitea
// API (same endpoint install.sh greps).
func latestReleaseTag() (string, error) {
	url := fmt.Sprintf("%s/repos/%s/releases/latest", updateAPI, updateRepo)
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("release lookup failed: HTTP %d", resp.StatusCode)
	}
	var r struct {
		TagName string `json:"tag_name"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return "", err
	}
	if r.TagName == "" {
		return "", fmt.Errorf("release lookup returned no tag")
	}
	return r.TagName, nil
}

// doUpdate checks for and installs a newer release. Returns a description of
// what happened, or "" when already up to date.
func doUpdate() (string, error) {
	tag, err := checkForUpdate()
	if err != nil {
		return "", err
	}
	if tag == "" {
		return "", nil
	}
	return installUpdate(tag)
}

// isSymlinkedExecutable reports whether the running binary was invoked via a
// symlink (e.g. ~/.local/bin/doit -> a source-checkout build). On macOS
// os.Executable() returns the symlink path itself, so Lstat detects it. A
// symlinked install is managed by whatever owns the target — like a dev
// workspace where the user builds from source — so self-update must never
// touch it.
func isSymlinkedExecutable() bool {
	exe, err := os.Executable()
	if err != nil {
		return false
	}
	fi, err := os.Lstat(exe)
	if err != nil {
		return false
	}
	return fi.Mode()&os.ModeSymlink != 0
}

// installUpdate downloads the binary for this platform from the given release
// and atomically replaces the current executable (temp file in the same
// directory + rename, so a mid-copy failure can't corrupt the install).
func installUpdate(tag string) (string, error) {
	if isSymlinkedExecutable() {
		return "", fmt.Errorf("symlinked install — refusing to replace the symlink target; install canonically (install.sh) to enable self-update")
	}
	asset, err := updateAssetName()
	if err != nil {
		return "", err
	}
	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("cannot locate current executable: %w", err)
	}

	url := fmt.Sprintf("%s/%s/releases/download/%s/%s", updateDL, updateRepo, tag, asset)
	client := &http.Client{Timeout: 60 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download failed: HTTP %d (no %s in %s?)", resp.StatusCode, asset, tag)
	}

	tmp, err := os.CreateTemp(filepath.Dir(exe), ".do-update-*")
	if err != nil {
		return "", fmt.Errorf("cannot write to %s: %w", filepath.Dir(exe), err)
	}
	defer os.Remove(tmp.Name())
	if _, err := io.Copy(tmp, resp.Body); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Chmod(0o755); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if err := os.Rename(tmp.Name(), exe); err != nil {
		return "", err
	}
	return fmt.Sprintf("updated to %s — restart to use it", tag), nil
}

// updateAssetName maps the runtime to the release asset name, matching the
// install.sh platform detection and the workflow's dist naming. The platform
// matrix lives in three places (install.sh, .gitea/workflows/build.yml,
// this function) — keep them in sync.
func updateAssetName() (string, error) {
	switch runtime.GOOS {
	case "darwin", "linux":
	default:
		return "", fmt.Errorf("unsupported OS: %s", runtime.GOOS)
	}
	arch := runtime.GOARCH
	switch arch {
	case "amd64", "arm64", "riscv64", "loong64":
	case "arm":
		// 32-bit ARM assets are named by GOARM variant (arm-v6, arm-v7);
		// the workflow builds both, install.sh ships both for armv6l/armv7l.
		arch = "arm-v" + buildGOARM()
	default:
		return "", fmt.Errorf("unsupported architecture: %s", arch)
	}
	return "do-" + runtime.GOOS + "-" + arch, nil
}

// buildGOARM returns the GOARM the running binary was built with ("6", "7"),
// defaulting to "7" (Go's built-in default). The runtime exposes no exported
// GOARM, so it's read from the embedded build info.
func buildGOARM() string {
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			if s.Key == "GOARM" && s.Value != "" {
				return s.Value
			}
		}
	}
	return "7"
}

// autoUpdate checks at most once per updatePeriod and installs a newer
// release if one exists. Runs in the TUI on startup. Returns a report string
// to show the user, or "" when there's nothing to report (throttled, dev
// build, or already up to date). The check timestamp is written on every
// completed attempt so a failure doesn't re-trigger on every launch.
func autoUpdate() (string, error) {
	if os.Getenv("DO_NO_UPDATE_CHECK") != "" || version == "dev" || isSymlinkedExecutable() {
		return "", nil
	}
	stateFile := updateCheckPath()
	if data, err := os.ReadFile(stateFile); err == nil {
		if t, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64); err == nil {
			if time.Since(time.Unix(t, 0)) < updatePeriod {
				return "", nil
			}
		}
	}

	msg, err := doUpdate()
	if dirErr := os.MkdirAll(filepath.Dir(stateFile), 0o755); dirErr == nil {
		os.WriteFile(stateFile, []byte(strconv.FormatInt(time.Now().Unix(), 10)), 0o644)
	}
	if err != nil {
		return "update check failed: " + err.Error(), err
	}
	return msg, nil // "" when already up to date
}

// compareVersions compares two "vX.Y.Z" version strings, ignoring any
// prerelease/build suffix. Returns -1, 0, or 1.
func compareVersions(a, b string) int {
	pa, pb := parseVersion(a), parseVersion(b)
	n := len(pa)
	if len(pb) > n {
		n = len(pb)
	}
	for i := 0; i < n; i++ {
		va, vb := 0, 0
		if i < len(pa) {
			va = pa[i]
		}
		if i < len(pb) {
			vb = pb[i]
		}
		if va < vb {
			return -1
		}
		if va > vb {
			return 1
		}
	}
	return 0
}

// parseVersion splits "v1.2.3-beta" into [1, 2, 3], ignoring non-numeric
// segments.
func parseVersion(s string) []int {
	s = strings.TrimPrefix(s, "v")
	if i := strings.Index(s, "-"); i >= 0 {
		s = s[:i]
	}
	parts := strings.Split(s, ".")
	out := make([]int, 0, len(parts))
	for _, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			n = 0
		}
		out = append(out, n)
	}
	return out
}

// printVersion prints the build version and platform.
func printVersion() {
	fmt.Printf("do %s (%s/%s)\n", version, runtime.GOOS, runtime.GOARCH)
}

// runUpdateCLI implements `do update` in CLI mode: checks, downloads, and
// replaces the current binary, printing progress to stdout.
func runUpdateCLI() {
	fmt.Println(dimStyle.Render("checking for updates..."))
	if version == "dev" {
		fmt.Fprintln(os.Stderr, errStyle.Render("error: dev build — re-run the install script instead: curl -fsSL https://git.standke.dev/xanderstrike/do/raw/branch/main/install.sh | sh"))
		os.Exit(1)
	}
	if isSymlinkedExecutable() {
		fmt.Println(dimStyle.Render("symlinked install — skipping self-update (the symlink target is managed elsewhere)"))
		return
	}
	tag, err := checkForUpdate()
	if err != nil {
		fmt.Fprintln(os.Stderr, errStyle.Render("error: "+err.Error()))
		os.Exit(1)
	}
	if tag == "" {
		fmt.Println(dimStyle.Render("already up to date (" + version + ")"))
		return
	}
	fmt.Println(dimStyle.Render("latest: " + tag))
	msg, err := installUpdate(tag)
	if err != nil {
		fmt.Fprintln(os.Stderr, errStyle.Render("error: "+err.Error()))
		fmt.Fprintln(os.Stderr, dimStyle.Render("hint: re-run the install script — curl -fsSL https://git.standke.dev/xanderstrike/do/raw/branch/main/install.sh | sh"))
		os.Exit(1)
	}
	fmt.Println(msg)
}
