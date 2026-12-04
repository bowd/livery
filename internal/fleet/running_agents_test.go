package fleet

import (
	"os/exec"
	"strings"
	"testing"
)

func TestEvaluateAgentStaleness(t *testing.T) {
	// 1. Codex 0.171.0 running while 0.172.0 is installed -> stale
	stale, ver, _ := EvaluateAgentStaleness(
		"codex", "codex",
		procMeta{Exe: "/Users/dev/.codex/packages/standalone/releases/0.171.0-aarch64-apple-darwin/bin/codex"},
		binMeta{Path: "/Users/dev/.local/bin/codex", Real: "/Users/dev/.codex/packages/standalone/releases/0.172.0-aarch64-apple-darwin/bin/codex", Version: "0.172.0"},
	)
	if !stale || ver != "0.171.0" {
		t.Fatalf("expected stale=true ver=0.171.0, got stale=%v ver=%q", stale, ver)
	}

	// 2. Codex 0.172.0 running while 0.172.0 is installed -> current (even if mtime is newer!)
	stale, ver, _ = EvaluateAgentStaleness(
		"codex", "codex",
		procMeta{Exe: "/Users/dev/.codex/packages/standalone/releases/0.172.0-aarch64-apple-darwin/bin/codex", Start: 1000},
		binMeta{Path: "/Users/dev/.local/bin/codex", Version: "0.172.0", Mtime: 9999},
	)
	if stale || ver != "0.172.0" {
		t.Fatalf("expected stale=false ver=0.172.0, got stale=%v ver=%q", stale, ver)
	}

	// 3. Antigravity running renamed .old binary -> stale
	stale, _, _ = EvaluateAgentStaleness(
		"agy", "agy",
		procMeta{Exe: "/Users/dev/.local/bin/agy.1795600188519242000.old"},
		binMeta{Path: "/Users/dev/.local/bin/agy", Real: "/Users/dev/.local/bin/agy", Version: "1.5.20"},
	)
	if !stale {
		t.Fatal("expected agy .old binary to be detected as stale")
	}

	// 4. Linux unlinked "(deleted)" binary -> stale
	stale, _, _ = EvaluateAgentStaleness(
		"agy", "agy",
		procMeta{Exe: "/home/dev/.local/bin/agy (deleted)"},
		binMeta{Path: "/home/dev/.local/bin/agy", Real: "/home/dev/.local/bin/agy", Version: "1.5.20"},
	)
	if !stale {
		t.Fatal("expected linux (deleted) binary to be detected as stale")
	}

	// 5. Claude 2.1.332 matching installed 2.1.332 -> current
	stale, ver, _ = EvaluateAgentStaleness(
		"claude", "2.1.332",
		procMeta{Exe: "/Users/dev/.local/share/claude/versions/2.1.332"},
		binMeta{Path: "/Users/dev/.local/bin/claude", Version: "2.1.332"},
	)
	if stale || ver != "2.1.332" {
		t.Fatalf("expected claude 2.1.332 current, got stale=%v ver=%q", stale, ver)
	}
}

func TestBuildResumeCommand(t *testing.T) {
	// Livery codex session with explicit resume UUID
	cmd := BuildResumeCommand(
		"codex",
		[]string{"sh", "-c", "...", "sh", "liv", "codex", "gateway", "--no-daemon"},
		[]string{"/home/dev/.local/bin/codex", "--dangerously-bypass-approvals-and-sandbox", "resume", "01a2212b-6e6a"},
		"/repo", "/repo",
	)
	if cmd != "liv codex gateway --no-daemon --dangerously-bypass-approvals-and-sandbox resume 01a2212b-6e6a" {
		t.Fatalf("unexpected codex resume cmd: %q", cmd)
	}

	// Direct agy session with different foreground CWD
	cmd = BuildResumeCommand(
		"agy",
		[]string{"/opt/homebrew/bin/fish", "-l"},
		[]string{"agy", "--dangerously-skip-permissions"},
		"/home/dev", "/home/dev/project",
	)
	if cmd != "cd /home/dev/project && agy --dangerously-skip-permissions --continue" {
		t.Fatalf("unexpected agy resume cmd: %q", cmd)
	}

	// Claude gateway inferred from shadow home mcp-config
	cmd = BuildResumeCommand(
		"claude",
		[]string{"/opt/homebrew/bin/fish", "-l"},
		[]string{"/Users/dev/.local/bin/claude", "--mcp-config=/Users/dev/.local/share/livery/homes/claude/claude-gateway/.shared-mcp.json", "--dangerously-skip-permissions"},
		"/repo", "/repo",
	)
	if !strings.Contains(cmd, "liv claude gateway") || !strings.Contains(cmd, "--dangerously-skip-permissions") || !strings.Contains(cmd, "--continue") {
		t.Fatalf("unexpected claude resume cmd: %q", cmd)
	}

	// Claude with discovered per-PID session ID overrides --continue with exact --resume <id>
	cmd = BuildResumeCommandWithSession(
		"claude",
		[]string{"/opt/homebrew/bin/fish", "-l"},
		[]string{"/Users/dev/.local/bin/claude", "--mcp-config=/Users/dev/.local/share/livery/homes/claude/claude-gateway/.shared-mcp.json", "--dangerously-skip-permissions", "--continue"},
		"/repo", "/repo", "75e626bd-10ec-4508-a603-c7afd12ed1dd",
	)
	if !strings.Contains(cmd, "--resume 75e626bd-10ec-4508-a603-c7afd12ed1dd") || strings.Contains(cmd, "--continue") {
		t.Fatalf("expected exact --resume without --continue, got: %q", cmd)
	}

	// Codex shell-wrapped liv profile preserves user -c reasoning flag while stripping injected provider configs
	cmd = BuildResumeCommandWithSession(
		"codex",
		[]string{"sh", "-c", "liv codex gateway --no-daemon"},
		[]string{
			"/home/dev/.local/bin/codex",
			"-c", `model_provider="company"`,
			"-c", `model_providers.company.base_url="https://example.invalid/v1"`,
			"-c", `shell_environment_policy.exclude=["KEY"]`,
			"--dangerously-bypass-approvals-and-sandbox",
			"-m", "gpt-6.2-sol",
			"-c", `model_reasoning_effort="medium"`,
		},
		"/work", "/work", "01a230be-569c-7723-8a8c-0c555beee09a",
	)
	if !strings.HasPrefix(cmd, "liv codex gateway --no-daemon") ||
		!strings.Contains(cmd, "-m gpt-6.2-sol") ||
		!strings.Contains(cmd, `model_reasoning_effort="medium"`) ||
		strings.Contains(cmd, "model_provider=") ||
		!strings.HasSuffix(cmd, "resume 01a230be-569c-7723-8a8c-0c555beee09a") {
		t.Fatalf("unexpected codex exact resume cmd: %q", cmd)
	}

	// AGY with --conversation=<id> in argv or discovered sessionID uses --resume <id>
	cmd = BuildResumeCommandWithSession(
		"agy",
		[]string{"/opt/homebrew/bin/fish", "-l"},
		[]string{"agy", "--dangerously-skip-permissions", "--mode=auto", "--continue"},
		"/home/dev", "/home/dev/app", "997c1a6e-b154-4c76-967d-eee793c65806",
	)
	wantAgy := "cd /home/dev/app && agy --dangerously-skip-permissions --mode auto --resume 997c1a6e-b154-4c76-967d-eee793c65806"
	if cmd != wantAgy {
		t.Fatalf("agy resume cmd = %q, want %q", cmd, wantAgy)
	}
}

func TestParseExitBannerSessionID(t *testing.T) {
	// Claude colored exit banner (uses last occurrence if scrollback has older exits)
	claudeScreen := "Resume this session with:\nclaude --resume 11111111-1111-1111-1111-111111111111\n...\nResume this session with:\n\x1b[36mclaude --resume 75e626bd-10ec-4508-a603-c7afd12ed1dd\x1b[0m\n"
	if got := ParseExitBannerSessionID("claude", claudeScreen); got != "75e626bd-10ec-4508-a603-c7afd12ed1dd" {
		t.Fatalf("claude banner = %q", got)
	}

	// Codex exit banner
	codexScreen := "Token usage: total=1234\nTo continue this session, run:\n\x1b[1mcodex resume 01a230ca-484e-7a22-a971-c0dbd0766542\x1b[0m\n"
	if got := ParseExitBannerSessionID("codex", codexScreen); got != "01a230ca-484e-7a22-a971-c0dbd0766542" {
		t.Fatalf("codex banner = %q", got)
	}

	// Antigravity exit banner
	agyScreen := "Resume with -c (or command below):\nagy --conversation=997c1a6e-b154-4c76-967d-eee793c65806\n"
	if got := ParseExitBannerSessionID("agy", agyScreen); got != "997c1a6e-b154-4c76-967d-eee793c65806" {
		t.Fatalf("agy banner = %q", got)
	}

	// OpenCode exit banner
	ocScreen := "Resume with: opencode --session ses_abc1234567\n"
	if got := ParseExitBannerSessionID("opencode", ocScreen); got != "ses_abc1234567" {
		t.Fatalf("opencode banner = %q", got)
	}
}

func TestBuildResumeArgvWithProfileEnvAndLegacyShims(t *testing.T) {
	// 1. Live envProfile preserves `liv claude gateway` even when launched inside interactive fish with NO --mcp-config in fgArgv
	got := BuildResumeCommandWithProfile(
		"claude",
		[]string{"/usr/bin/fish", "-l"},
		[]string{"/home/dev/.local/bin/claude", "--dangerously-skip-permissions"},
		"/home/dev/proj",
		"/home/dev/proj",
		"229e9211-80a2-47d7-9d36-5bc5c3b54ae4",
		"gateway",
	)
	want := "liv claude gateway --dangerously-skip-permissions --resume 229e9211-80a2-47d7-9d36-5bc5c3b54ae4"
	if got != want {
		t.Fatalf("envProfile claude resume = %q, want %q", got, want)
	}

	// 2. Live envProfile overrides stale tab startup argv (tab originally opened with `liv claude personal`, user later ran `liv claude gateway`)
	gotSwitch := BuildResumeCommandWithProfile(
		"claude",
		[]string{"/usr/bin/fish", "-lic", "command $argv[2..]; exec $argv[1] -li", "/usr/bin/fish", "liv", "claude", "personal"},
		[]string{"/home/dev/.local/bin/claude"},
		"/home/dev/proj",
		"/home/dev/proj",
		"aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee",
		"gateway",
	)
	wantSwitch := "liv claude gateway --resume aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
	if gotSwitch != wantSwitch {
		t.Fatalf("switched profile = %q, want %q", gotSwitch, wantSwitch)
	}

	// 3. Legacy shim `claude-gateway` in termArgv still resolves to `liv claude gateway`
	gotShim := BuildResumeCommandWithProfile(
		"claude",
		[]string{"sh", "-c", "exec fish -lic ...", "sh", "claude-gateway", "--dangerously-skip-permissions"},
		[]string{"/home/dev/.local/bin/claude", "--dangerously-skip-permissions"},
		"/home/dev/proj",
		"/home/dev/proj",
		"11111111-2222-3333-4444-555555555555",
		"",
	)
	wantShim := "liv claude gateway --dangerously-skip-permissions --resume 11111111-2222-3333-4444-555555555555"
	if gotShim != wantShim {
		t.Fatalf("legacy shim = %q, want %q", gotShim, wantShim)
	}

	// 4. Background-shell-only status matcher matches Claude idle-with-bg-shell messages and not active tool work
	for _, m := range []string{"1 shell still running", "2 shells still running"} {
		if !bgShellOnlyStatusRe.MatchString(m) {
			t.Fatalf("expected bgShellOnlyStatusRe to match %q", m)
		}
	}
	for _, m := range []string{"Reading /tmp/file.md", "Running bash command", "Working"} {
		if bgShellOnlyStatusRe.MatchString(m) {
			t.Fatalf("did not expect bgShellOnlyStatusRe to match %q", m)
		}
	}
}

func TestExtractSemverFromBinRealpath(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"/Users/dev/.local/share/claude/versions/2.1.336", "2.1.336"},
		{"/home/dev/.codex/packages/standalone/releases/0.174.0-x86_64-unknown-linux-musl/bin/codex", "0.174.0"},
		{"/Users/dev/.codex/packages/standalone/releases/v0.174.0-aarch64-apple-darwin/bin/codex", "0.174.0"},
		{"/Users/dev/.local/bin/agy", ""},
		{"/home/dev/.opencode/bin/opencode", ""},
	}
	for _, tc := range cases {
		if got := extractSemverFromBinRealpath(tc.in); got != tc.want {
			t.Errorf("extractSemverFromBinRealpath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestParseLsofFpnAndProbeOutput(t *testing.T) {
	lsofTxt := strings.Join([]string{
		"p42970",
		"n/Users/dev/.codex/logs_2.sqlite-shm",
		"n/Users/dev/.codex/packages/standalone/releases/0.174.0-aarch64-apple-darwin/bin/codex",
		"n/Users/dev/.codex/state_5.sqlite-wal",
		"p43659",
		"n/Users/dev/.local/bin/agy",
	}, "\n")
	exes := parseLsofFpn(lsofTxt, func(p string) string {
		if isHarnessExecutablePath(p) {
			return p
		}
		return ""
	})
	if exes[42970] != "/Users/dev/.codex/packages/standalone/releases/0.174.0-aarch64-apple-darwin/bin/codex" {
		t.Fatalf("unexpected codex exe: %q", exes[42970])
	}
	if exes[43659] != "/Users/dev/.local/bin/agy" {
		t.Fatalf("unexpected agy exe: %q", exes[43659])
	}

	lsofSess := strings.Join([]string{
		"p100",
		"n/Users/dev/.codex/sessions/2026/12/04/rollout-2026-12-04T10-00-00-01a230be-569c-7723-8a8c-0c555beee09a.jsonl",
		"p200",
		"n/Users/dev/.gemini/antigravity-cli/conversations/997c1a6e-b154-4c76-967d-eee793c65806.db-wal",
	}, "\n")
	sess := parseLsofFpn(lsofSess, extractSessionIDFromOpenPath)
	if sess[100] != "01a230be-569c-7723-8a8c-0c555beee09a" {
		t.Fatalf("codex sess = %q", sess[100])
	}
	if sess[200] != "997c1a6e-b154-4c76-967d-eee793c65806" {
		t.Fatalf("agy sess = %q", sess[200])
	}

	// Batched Linux + remote macOS probe output with shell-wrapped REALPID remapping
	probeOut := strings.Join([]string{
		"NOW=2000",
		"BIN|claude|/home/dev/.local/bin/claude|/home/dev/.local/share/claude/versions/2.1.336|1500|2.1.336",
		"REALPID|10|11",
		"EXE|10|11|/home/dev/.local/share/claude/versions/2.1.332",
		"AGE|11|120",
		"PROF|10|gateway",
		"SESS|10|75e626bd-10ec-4508-a603-c7afd12ed1dd",
		"MAP|20|21",
		"EXER|21|/Users/dev/.local/bin/agy",
		"ETMAC|21|01:00",
		"PROFR|21|work",
		"SESSR|21|997c1a6e-b154-4c76-967d-eee793c65806",
	}, "\n")
	pr := parseProbeOutput(probeOut, 2000)
	if pr.Bins["claude"].Version != "2.1.336" {
		t.Fatalf("claude bin ver = %q", pr.Bins["claude"].Version)
	}
	p10 := pr.Procs[10]
	if p10.RealPID != 11 || p10.AgeS != 120 || p10.Start != 1880 || p10.Profile != "gateway" || p10.SessionID != "75e626bd-10ec-4508-a603-c7afd12ed1dd" {
		t.Fatalf("unexpected p10: %+v", p10)
	}
	p20 := pr.Procs[20]
	if p20.Exe != "/Users/dev/.local/bin/agy" || p20.AgeS != 60 || p20.Start != 1940 || p20.Profile != "work" || p20.SessionID != "997c1a6e-b154-4c76-967d-eee793c65806" {
		t.Fatalf("unexpected p20: %+v", p20)
	}
}

func TestRemoteProbeScriptValidShellAndVerFromReal(t *testing.T) {
	for _, includeResume := range []bool{false, true} {
		script := buildRemoteProbeScript([]int{101, 202}, []string{"claude", "codex"}, includeResume)
		if strings.Contains(script, "%!") {
			t.Fatalf("fmt.Sprintf error in remote probe script (resume=%v)", includeResume)
		}
		cmd := exec.Command("sh", "-n")
		cmd.Stdin = strings.NewReader(script)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("sh -n failed (resume=%v): %v\n%s", includeResume, err, string(out))
		}
	}

	// Verify pure-POSIX ver_from_real matches both claude and codex release paths
	checkSh := `
ver_from_real() {
  case "$1" in
    */versions/*) s=${1##*/versions/} ;;
    */releases/*) s=${1##*/releases/} ;;
    *) return 0 ;;
  esac
  s=${s#v}
  s=${s%%/*}
  s=${s%%-*}
  s=${s%%+*}
  case "$s" in
    *[!0-9.]*|""|*..*|.*|*.) ;;
    *.*.*) printf '%s\n' "$s" ;;
  esac
}
printf '%s|%s|%s\n' \
  "$(ver_from_real /home/dev/.local/share/claude/versions/2.1.336)" \
  "$(ver_from_real /home/dev/.codex/packages/standalone/releases/0.174.0-x86_64-unknown-linux-musl/bin/codex)" \
  "$(ver_from_real /home/dev/.local/bin/agy)"
`
	out, err := exec.Command("sh", "-c", checkSh).CombinedOutput()
	if err != nil {
		t.Fatalf("ver_from_real sh test failed: %v\n%s", err, string(out))
	}
	if got := strings.TrimSpace(string(out)); got != "2.1.336|0.174.0|" {
		t.Fatalf("ver_from_real output = %q, want %q", got, "2.1.336|0.174.0|")
	}
}

func TestRemoteSpeculativeScriptValidShellAndPython(t *testing.T) {
	for _, includeResume := range []bool{false, true} {
		script := buildRemoteSpeculativeScript([]string{"claude", "codex"}, includeResume)
		if strings.Contains(script, "%!") {
			t.Fatalf("fmt.Sprintf error in remote speculative script (resume=%v)", includeResume)
		}
		cmd := exec.Command("sh", "-n")
		cmd.Stdin = strings.NewReader(script)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("sh -n failed on speculative script (resume=%v): %v\n%s", includeResume, err, string(out))
		}
		if pyBin, err := exec.LookPath("python3"); err == nil {
			_, rest, ok := strings.Cut(script, "<<'PY_SPEC_PROBE_EOF'\n")
			if !ok {
				t.Fatalf("missing heredoc marker in speculative script")
			}
			pySrc, _, ok := strings.Cut(rest, "\nPY_SPEC_PROBE_EOF")
			if !ok {
				t.Fatalf("missing heredoc end in speculative script")
			}
			pyCmd := exec.Command(pyBin, "-c", "import sys; compile(sys.stdin.read(), '<spec>', 'exec')")
			pyCmd.Stdin = strings.NewReader(pySrc)
			if out, err := pyCmd.CombinedOutput(); err != nil {
				t.Fatalf("python compile failed (resume=%v): %v\n%s", includeResume, err, string(out))
			}
		}
	}

	if got := normalizeProbeHarnesses(nil); len(got) != 4 {
		t.Fatalf("normalizeProbeHarnesses(nil) = %v, want 4 defaults", got)
	}
	if got := normalizeProbeHarnesses([]string{}); len(got) != 0 {
		t.Fatalf("normalizeProbeHarnesses(empty) = %v, want empty skip", got)
	}
	if !isSemverComm("2.1.336") || isSemverComm("bash") || isSemverComm("2.1") {
		t.Fatalf("unexpected isSemverComm behavior")
	}
}

func TestAgentProcCacheRoundTripAndInvalidate(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())

	saveAgentProcCache(map[string]machineProcProbe{
		"box-a": {
			Bins: map[string]binMeta{
				"claude": {Path: "/home/dev/.local/bin/claude", Version: "2.1.336", Mtime: 1000},
			},
			Procs: map[int]procMeta{
				42: {Exe: "/home/dev/.local/share/claude/versions/2.1.336", Start: 900, SessionID: "secret-sess"},
				99: {Exe: "/home/dev/.local/share/claude/versions/2.1.333", Start: 800},
			},
		},
	})

	loaded := loadAgentProcCache()
	entry, ok := loaded.Machines["box-a"]
	if !ok || entry.ProbedAt == 0 || entry.Probe.Bins["claude"].Version != "2.1.336" {
		t.Fatalf("unexpected loaded cache entry: %+v", entry)
	}
	if entry.Probe.Procs[42].SessionID != "" {
		t.Fatalf("expected volatile SessionID stripped from proc cache, got %q", entry.Probe.Procs[42].SessionID)
	}

	InvalidateAgentProcPID("box-a", 99)
	loaded2 := loadAgentProcCache()
	if loaded2.Machines["box-a"].ProbedAt != 0 {
		t.Fatalf("expected ProbedAt=0 after invalidate, got %d", loaded2.Machines["box-a"].ProbedAt)
	}
	if _, exists := loaded2.Machines["box-a"].Probe.Procs[99]; exists {
		t.Fatalf("expected pid 99 deleted after invalidate")
	}
	if _, exists := loaded2.Machines["box-a"].Probe.Procs[42]; !exists {
		t.Fatalf("expected sibling pid 42 preserved after invalidate")
	}

	unlock := TryAcquireAgentRefreshLock()
	if unlock == nil {
		t.Fatalf("expected to acquire refresh lock")
	}
	if second := TryAcquireAgentRefreshLock(); second != nil {
		second()
		t.Fatalf("expected second non-blocking lock acquisition to fail while held")
	}
	unlock()
}
