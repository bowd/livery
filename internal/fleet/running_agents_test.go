package fleet

import (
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
		[]string{"/Users/dev/.local/bin/claude", "--mcp-config=/Users/dev/.local/share/agent-config/homes/claude/claude-gateway/.shared-mcp.json", "--dangerously-skip-permissions"},
		"/repo", "/repo",
	)
	if !strings.Contains(cmd, "liv claude gateway") || !strings.Contains(cmd, "--dangerously-skip-permissions") || !strings.Contains(cmd, "--continue") {
		t.Fatalf("unexpected claude resume cmd: %q", cmd)
	}

	// Claude with discovered per-PID session ID overrides --continue with exact --resume <id>
	cmd = BuildResumeCommandWithSession(
		"claude",
		[]string{"/opt/homebrew/bin/fish", "-l"},
		[]string{"/Users/dev/.local/bin/claude", "--mcp-config=/Users/dev/.local/share/agent-config/homes/claude/claude-gateway/.shared-mcp.json", "--dangerously-skip-permissions", "--continue"},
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
