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
}
