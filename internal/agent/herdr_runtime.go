package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/bowd/livery/internal/fleet"
)

// HerdrRuntime is an optional Runtime adapter backed by `hc` (Herdr).
// None of the core persistent agent model, hooks, or direct foreground workflow require it;
// when `hc` is installed it unlocks `--bg` / `deploy`, `attach`, idle-aware `pause`, and
// in-place `adopt <herdr-addr>`.
type HerdrRuntime struct {
	Bin string // optional override (mainly for testing with a fake `hc`)
}

func (h *HerdrRuntime) binPath() string {
	if h != nil && strings.TrimSpace(h.Bin) != "" {
		return h.Bin
	}
	if p, err := exec.LookPath("hc"); err == nil {
		return p
	}
	home, _ := os.UserHomeDir()
	for _, c := range []string{
		filepath.Join(home, ".local", "bin", "hc"),
		"/opt/homebrew/bin/hc",
		"/usr/local/bin/hc",
	} {
		if st, err := os.Stat(c); err == nil && !st.IsDir() && st.Mode().Perm()&0o111 != 0 {
			return c
		}
	}
	return ""
}

func (h *HerdrRuntime) Name() string    { return "herdr" }
func (h *HerdrRuntime) Available() bool { return h.binPath() != "" }

type hcTermJSON struct {
	Address    string            `json:"address"`
	Argv       []string          `json:"argv"`
	CWD        string            `json:"cwd"`
	State      string            `json:"state"`
	Title      string            `json:"title"`
	PID        int               `json:"pid"`
	Labels     map[string]string `json:"labels"`
	Foreground *struct {
		Argv []string `json:"argv"`
		CWD  string   `json:"cwd"`
		Name string   `json:"name"`
		PID  int      `json:"pid"`
	} `json:"foreground"`
	Status *struct {
		App   string `json:"app"`
		State string `json:"state"`
		Msg   string `json:"msg"`
	} `json:"status"`
}

func (h *HerdrRuntime) getTerminal(ctx context.Context, addr string) (*hcTermJSON, error) {
	bin := h.binPath()
	if bin == "" {
		return nil, fmt.Errorf("hc binary not found on PATH")
	}
	out, err := exec.CommandContext(ctx, bin, "get", addr, "--json").Output()
	if err != nil {
		return nil, err
	}
	var doc hcTermJSON
	if err := json.Unmarshal(out, &doc); err != nil {
		return nil, err
	}
	return &doc, nil
}

func (h *HerdrRuntime) SpawnBackground(ctx context.Context, req SpawnRequest) (string, error) {
	bin := h.binPath()
	if bin == "" {
		return "", fmt.Errorf("hc binary not found on PATH (omit --bg to run directly in this terminal)")
	}
	args := []string{"run", "--bg", "--keep", "--json", "--no-parent", "--outlive-parent", "--no-notify"}
	if req.Name != "" {
		args = append(args, "--name", req.Name)
	}
	if req.CWD != "" {
		args = append(args, "--cwd", req.CWD)
	}
	if len(req.Labels) > 0 {
		keys := make([]string, 0, len(req.Labels))
		for k := range req.Labels {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if strings.TrimSpace(req.Labels[k]) != "" {
				args = append(args, "--label", k+"="+req.Labels[k])
			}
		}
	}

	// Wrap in an interactive login shell so `pause`/`reload` exit back to a live shell
	// without tearing down the Herdr tab. ExecArgv never contains LIVERY_IDENTITY_TOKEN.
	wrapper := `shell=${SHELL:-/bin/sh}
case "${shell##*/}" in
  fish) exec "$shell" -lic 'command $argv[2..]; exec $argv[1] -li' "$shell" "$@" ;;
  sh|bash|zsh|dash|ksh) exec "$shell" -lic '"$@"; exec "$0" -li' "$shell" "$@" ;;
  *) exec sh -ic '"$@"; exec "${SHELL:-sh}" -i' sh "$@" ;;
esac`
	args = append(args, "--", "sh", "-c", wrapper, "sh")
	args = append(args, req.ExecArgv...)

	out, err := exec.CommandContext(ctx, bin, args...).Output()
	if err != nil {
		return "", fmt.Errorf("hc run failed: %w", err)
	}
	var spawned struct {
		Address string `json:"address"`
	}
	if err := json.Unmarshal(out, &spawned); err != nil || strings.TrimSpace(spawned.Address) == "" {
		return "", fmt.Errorf("hc run returned unexpected output: %s", strings.TrimSpace(string(out)))
	}
	return spawned.Address, nil
}

func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	for _, r := range s {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || strings.ContainsRune("@%+=:,./-_", r)) {
			return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
		}
	}
	return s
}

func formatShellCmd(argv []string) string {
	parts := make([]string, 0, len(argv))
	for _, a := range argv {
		parts = append(parts, shellQuote(a))
	}
	return strings.Join(parts, " ")
}

func (h *HerdrRuntime) SendExec(ctx context.Context, handle string, execArgv []string) error {
	bin := h.binPath()
	if bin == "" {
		return fmt.Errorf("hc binary not found on PATH")
	}
	cmdLine := formatShellCmd(execArgv)
	if out, err := exec.CommandContext(ctx, bin, "send", handle, cmdLine).CombinedOutput(); err != nil {
		return fmt.Errorf("hc send %s: %w (%s)", handle, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func (h *HerdrRuntime) Attach(ctx context.Context, handle string) error {
	bin := h.binPath()
	if bin == "" {
		return fmt.Errorf("hc binary not found on PATH")
	}
	cmd := exec.CommandContext(ctx, bin, "attach", handle)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

func isHerdrHarnessFG(g *hcTermJSON) bool {
	if g == nil || g.State != "live" || g.Foreground == nil {
		return false
	}
	app := ""
	if g.Status != nil {
		app = strings.ToLower(strings.TrimSpace(g.Status.App))
	}
	if app == "claude" || app == "claude-code" || app == "codex" || app == "agy" || app == "antigravity" || app == "opencode" || app == "openclaw" {
		return true
	}
	fg := strings.ToLower(strings.TrimSpace(g.Foreground.Name))
	if fg == "claude" || fg == "codex" || fg == "agy" || fg == "opencode" || fg == "openclaw" {
		return true
	}
	if len(g.Foreground.Argv) > 0 {
		base := strings.ToLower(filepath.Base(g.Foreground.Argv[0]))
		if base == "claude" || base == "codex" || base == "agy" || base == "opencode" || base == "openclaw" || strings.Contains(g.Foreground.Argv[0], "/claude/versions/") {
			return true
		}
	}
	return false
}

func (h *HerdrRuntime) IsAlive(ctx context.Context, handle string) (alive bool, hasTerminal bool) {
	if strings.TrimSpace(handle) == "" || !h.Available() {
		return false, false
	}
	g, err := h.getTerminal(ctx, handle)
	if err != nil || g == nil || g.State != "live" {
		return false, false
	}
	return isHerdrHarnessFG(g), true
}

func (h *HerdrRuntime) SetLabels(ctx context.Context, handle string, labels map[string]string) error {
	bin := h.binPath()
	if bin == "" || strings.TrimSpace(handle) == "" || len(labels) == 0 {
		return nil
	}
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	args := []string{"label", handle}
	for _, k := range keys {
		args = append(args, k+"="+labels[k])
	}
	return exec.CommandContext(ctx, bin, args...).Run()
}

var herdrBGShellRe = regexp.MustCompile(`(?i)^\d+\s+shells?\s+still\s+running$`)

func (h *HerdrRuntime) isIdleForPause(ctx context.Context, bin, handle string, g *hcTermJSON) (bool, string) {
	st := "idle"
	msg := ""
	if g != nil && g.Status != nil {
		if g.Status.State != "" {
			st = g.Status.State
		}
		msg = strings.TrimSpace(g.Status.Msg)
	}
	if st == "idle" || st == "done" {
		return true, st
	}
	if st == "working" && herdrBGShellRe.MatchString(msg) {
		if out, err := exec.CommandContext(ctx, bin, "read", handle, "--lines", "10").Output(); err == nil {
			if !strings.Contains(strings.ToLower(string(out)), "esc to interrupt") {
				return true, "idle (bg shell)"
			}
		}
	}
	return false, st
}

func (h *HerdrRuntime) StopGraceful(ctx context.Context, handle, harness string, waitIdle, force bool, poll, timeout time.Duration) (StopResult, error) {
	bin := h.binPath()
	if bin == "" {
		return StopResult{}, fmt.Errorf("hc binary not found on PATH")
	}
	if poll <= 0 {
		poll = 2 * time.Second
	}
	if timeout <= 0 {
		timeout = 15 * time.Minute
	}

	g, err := h.getTerminal(ctx, handle)
	if err != nil {
		return StopResult{Exited: true, TerminalClosed: true}, nil
	}
	if g.State != "live" {
		return StopResult{Exited: true, TerminalClosed: true}, nil
	}
	if !isHerdrHarnessFG(g) {
		return StopResult{Exited: true, TerminalClosed: false}, nil
	}

	// Optional wait-until-idle phase
	if waitIdle && !force {
		deadline := time.Now().Add(timeout)
		for {
			cur, err := h.getTerminal(ctx, handle)
			if err != nil || cur.State != "live" {
				return StopResult{Exited: true, TerminalClosed: true}, nil
			}
			if !isHerdrHarnessFG(cur) {
				return StopResult{Exited: true, TerminalClosed: false}, nil
			}
			if idle, _ := h.isIdleForPause(ctx, bin, handle, cur); idle {
				g = cur
				break
			}
			if time.Now().After(deadline) {
				return StopResult{}, fmt.Errorf("%s: timed out waiting for idle", handle)
			}
			select {
			case <-ctx.Done():
				return StopResult{}, ctx.Err()
			case <-time.After(poll):
			}
		}
	}

	oldPID := 0
	if g.Foreground != nil {
		oldPID = g.Foreground.PID
	}
	curState := ""
	if g.Status != nil {
		curState = g.Status.State
	}
	if force && (curState == "working" || curState == "blocked") {
		_ = exec.CommandContext(ctx, bin, "interrupt", handle).Run()
		time.Sleep(1200 * time.Millisecond)
	}

	switch harness {
	case "claude", "agy":
		_ = exec.CommandContext(ctx, bin, "send", handle, "/exit").Run()
	case "codex":
		_ = exec.CommandContext(ctx, bin, "keys", handle, "ctrl+c").Run()
		time.Sleep(350 * time.Millisecond)
		_ = exec.CommandContext(ctx, bin, "keys", handle, "ctrl+c").Run()
	case "opencode":
		_ = exec.CommandContext(ctx, bin, "keys", handle, "ctrl+c").Run()
	default:
		_ = exec.CommandContext(ctx, bin, "keys", handle, "ctrl+c").Run()
	}

	exited := false
	closed := false
	for attempt := 0; attempt < 24; attempt++ {
		time.Sleep(400 * time.Millisecond)
		cur, err := h.getTerminal(ctx, handle)
		if err != nil || cur.State != "live" {
			exited = true
			closed = true
			break
		}
		if cur.Foreground == nil || (oldPID > 0 && cur.Foreground.PID != oldPID) || !isHerdrHarnessFG(cur) {
			exited = true
			break
		}
	}
	if !exited {
		return StopResult{}, fmt.Errorf("%s did not exit %s cleanly", handle, harness)
	}

	bannerSID := ""
	if out, err := exec.CommandContext(ctx, bin, "read", handle, "--lines", "45").Output(); err == nil {
		bannerSID = fleet.ParseExitBannerSessionID(harness, string(out))
	}
	return StopResult{
		Exited:          true,
		TerminalClosed:  closed,
		BannerSessionID: bannerSID,
	}, nil
}

func (h *HerdrRuntime) InspectTerminal(ctx context.Context, addr string) (*TerminalSnapshot, error) {
	g, err := h.getTerminal(ctx, addr)
	if err != nil {
		return nil, fmt.Errorf("hc get %s: %w", addr, err)
	}
	if g.State != "live" || g.Foreground == nil {
		return nil, fmt.Errorf("%s is not running a live agent", addr)
	}
	machine := ""
	if m, _, ok := strings.Cut(g.Address, "/"); ok {
		machine = m
	}
	cwd := g.Foreground.CWD
	if cwd == "" {
		cwd = g.CWD
	}
	where := ""
	if g.Labels != nil {
		where = g.Labels["where"]
	}
	state := "idle"
	if g.Status != nil && g.Status.State != "" {
		state = g.Status.State
	}

	// Enrich with session ID, harness, and profile from fleet's live agent probe when available
	var matched *fleet.RunningAgent
	agents := fleet.CheckRunningAgentsWithOptions(ctx, nil, fleet.CheckAgentsOptions{
		IncludeResumeInfo: true,
		UseProbeCache:     false,
	})
	for i := range agents {
		if agents[i].Address == g.Address || agents[i].Address == addr {
			matched = &agents[i]
			break
		}
	}

	harness := ""
	sessID := ""
	if matched != nil {
		harness = matched.Harness
		sessID = matched.SessionID
	}
	if harness == "" {
		app := ""
		if g.Status != nil {
			app = g.Status.App
		}
		for _, cand := range []string{app, g.Foreground.Name} {
			switch strings.ToLower(strings.TrimSpace(cand)) {
			case "claude", "claude-code":
				harness = "claude"
			case "codex":
				harness = "codex"
			case "agy", "antigravity":
				harness = "agy"
			case "opencode":
				harness = "opencode"
			}
			if harness != "" {
				break
			}
		}
	}
	if harness == "" {
		return nil, fmt.Errorf("%s foreground (%s) is not a recognized harness", addr, g.Foreground.Name)
	}
	if sessID == "" {
		sessID = fleet.ExtractArgvSessionID(harness, g.Foreground.Argv)
	}

	// Detect Livery profile from resume_cmd or term/fg argv
	profile := ""
	if matched != nil && strings.HasPrefix(matched.ResumeCmd, "liv "+harness+" ") {
		fields := strings.Fields(matched.ResumeCmd)
		if len(fields) >= 3 && !strings.HasPrefix(fields[2], "-") {
			profile = fields[2]
		}
	}

	return &TerminalSnapshot{
		Address:    g.Address,
		Machine:    machine,
		Harness:    harness,
		Profile:    profile,
		CWD:        cwd,
		State:      state,
		PID:        g.Foreground.PID,
		Argv:       g.Foreground.Argv,
		TermArgv:   g.Argv,
		SessionID:  sessID,
		Where:      where,
		DirectPID1: g.PID > 0 && g.Foreground.PID == g.PID,
	}, nil
}
