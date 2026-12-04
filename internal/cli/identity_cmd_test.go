package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bowd/livery/internal/identity"
)

func TestParseHarnessLaunchArgs(t *testing.T) {
	profiles := map[string]map[string]any{
		"claude-gateway": {"id": "claude-gateway", "harness": "claude", "profile": "gateway"},
		"claude-default": {"id": "claude-default", "harness": "claude", "profile": "default"},
	}

	// 1. Legacy explicit profile + raw harness flags (including -c)
	prof, opts, pass, err := parseHarnessLaunchArgs(profiles, "claude", []string{"gateway", "-c", "--dangerously-skip-permissions"})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if prof != "gateway" || opts.hasIdentityFlags() || strings.Join(pass, " ") != "-c --dangerously-skip-permissions" {
		t.Fatalf("unexpected parse: prof=%q opts=%+v pass=%v", prof, opts, pass)
	}

	// 2. Omitted profile + --role + harness flags
	prof, opts, pass, err = parseHarnessLaunchArgs(profiles, "claude", []string{"--role", "builder", "--model", "opus"})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if prof != "" || len(opts.Roles) != 1 || opts.Roles[0] != "builder" || strings.Join(pass, " ") != "--model opus" {
		t.Fatalf("unexpected parse: prof=%q opts=%+v pass=%v", prof, opts, pass)
	}

	// 3. Explicit profile + CSV roles + repeatable --role + --meta + --doc + `--` separator
	prof, opts, pass, err = parseHarnessLaunchArgs(profiles, "claude", []string{
		"gateway", "--role=builder,reviewer", "-r", "qa", "--meta", "task=pr-42", "--doc", "NOTES.md", "--", "-r", "raw-arg",
	})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if prof != "gateway" || strings.Join(opts.Roles, ",") != "builder,reviewer,qa" || opts.Meta["task"] != "pr-42" ||
		len(opts.DocPaths) != 1 || opts.DocPaths[0] != "NOTES.md" || strings.Join(pass, " ") != "-r raw-arg" {
		t.Fatalf("unexpected parse: prof=%q opts=%+v pass=%v", prof, opts, pass)
	}

	// 4. Omitted profile + --role + positional prompt text
	prof, opts, pass, err = parseHarnessLaunchArgs(profiles, "claude", []string{"--role", "builder", "fix the bug"})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if prof != "" || len(opts.Roles) != 1 || strings.Join(pass, "|") != "fix the bug" {
		t.Fatalf("unexpected parse: prof=%q opts=%+v pass=%v", prof, opts, pass)
	}

	// 5. Unknown profile with no identity flags preserves legacy error behavior
	prof, opts, pass, err = parseHarnessLaunchArgs(profiles, "claude", []string{"does-not-exist", "--foo"})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if prof != "does-not-exist" || strings.Join(pass, " ") != "--foo" {
		t.Fatalf("expected legacy unknown profile passthrough, got prof=%q pass=%v", prof, pass)
	}

	// 6. Reserved metadata key rejected cleanly
	if _, _, _, err := parseHarnessLaunchArgs(profiles, "claude", []string{"--meta", "roles=admin"}); err == nil {
		t.Fatalf("expected reserved meta key to be rejected")
	}

	// 7. --dry-run works before or after profile, and stops after `--`
	prof, opts, pass, err = parseHarnessLaunchArgs(profiles, "claude", []string{"--dry-run", "gateway", "--model", "opus"})
	if err != nil || !opts.DryRun || prof != "gateway" || strings.Join(pass, " ") != "--model opus" {
		t.Fatalf("unexpected --dry-run before profile parse: prof=%q opts=%+v pass=%v err=%v", prof, opts, pass, err)
	}
	prof, opts, pass, err = parseHarnessLaunchArgs(profiles, "claude", []string{"gateway", "--dry-run", "--role", "builder", "--", "--dry-run"})
	if err != nil || !opts.DryRun || prof != "gateway" || len(opts.Roles) != 1 || strings.Join(pass, " ") != "--dry-run" {
		t.Fatalf("unexpected --dry-run after profile parse: prof=%q opts=%+v pass=%v err=%v", prof, opts, pass, err)
	}
}

func captureRunStdout(t *testing.T, args []string, stdinData []byte) (int, string) {
	t.Helper()
	origOut := os.Stdout
	origIn := os.Stdin
	rOut, wOut, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = wOut

	if stdinData != nil {
		rIn, wIn, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		_, _ = wIn.Write(stdinData)
		_ = wIn.Close()
		os.Stdin = rIn
		defer func() {
			os.Stdin = origIn
			_ = rIn.Close()
		}()
	}

	rc := Run(args)
	_ = wOut.Close()
	os.Stdout = origOut

	var buf bytes.Buffer
	_, _ = buf.ReadFrom(rOut)
	_ = rOut.Close()
	return rc, strings.TrimSpace(buf.String())
}

func TestIDAndHookCLIEndToEnd(t *testing.T) {
	stateDir := t.TempDir()
	t.Setenv(identity.EnvStateDir, stateDir)
	t.Setenv("HC_TERMINAL_ID", "")

	// 1. Outside a verified identity, `liv id verify` fails closed (exit 3) and `liv hook` fast-paths to {}.
	t.Setenv(identity.EnvIdentityID, "")
	t.Setenv(identity.EnvIdentityToken, "")
	if rc, _ := captureRunStdout(t, []string{"id", "verify"}, nil); rc != identity.ExitUnverified {
		t.Fatalf("expected liv id verify without env to exit %d, got %d", identity.ExitUnverified, rc)
	}
	if rc, out := captureRunStdout(t, []string{"hook", "claude", "session-start"}, []byte(`{"session_id":"s0"}`)); rc != 0 || out != "{}" {
		t.Fatalf("expected unmanaged hook fast-path {}, got rc=%d out=%q", rc, out)
	}

	// 2. Prepare a mock workspace with docs/roles/builder.md and mint a live identity bound to current PID.
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	docPath := filepath.Join(ws, "docs", "roles", "builder.md")
	if err := os.MkdirAll(filepath.Dir(docPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(docPath, []byte("# Builder\nRun unit tests before commit.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	store := identity.NewStore(stateDir)
	rec, token, err := store.Mint(identity.MintOptions{
		Kind:    "ephemeral",
		Roles:   []string{"builder"},
		Harness: "claude",
		Profile: "gateway",
		CWD:     ws,
		RootPID: os.Getpid(),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(identity.EnvIdentityID, rec.ID)
	t.Setenv(identity.EnvIdentityToken, token)

	// 3. `liv id verify` & `liv id whoami --json` succeed with real PID verification.
	if rc, _ := captureRunStdout(t, []string{"id", "verify"}, nil); rc != 0 {
		t.Fatalf("expected liv id verify to exit 0, got %d", rc)
	}
	rc, whoJSON := captureRunStdout(t, []string{"id", "whoami", "--json"}, nil)
	if rc != 0 {
		t.Fatalf("expected liv id whoami --json exit 0, got %d", rc)
	}
	var who map[string]any
	if err := json.Unmarshal([]byte(whoJSON), &who); err != nil {
		t.Fatalf("invalid whoami json: %v\n%s", err, whoJSON)
	}
	if who["id"] != rec.ID || who["verified"] != true {
		t.Fatalf("unexpected whoami payload: %+v", who)
	}

	// 4. `liv id meta set/get/unset` works and rejects reserved keys.
	if rc, _ := captureRunStdout(t, []string{"id", "meta", "set", "roles", "root"}, nil); rc == 0 {
		t.Fatalf("expected reserved meta key `roles` to be rejected")
	}
	if rc, _ := captureRunStdout(t, []string{"id", "meta", "set", "hyphae.handle", "builder-1"}, nil); rc != 0 {
		t.Fatalf("expected liv id meta set to succeed, got %d", rc)
	}
	if rc, val := captureRunStdout(t, []string{"id", "meta", "get", "hyphae.handle"}, nil); rc != 0 || val != "builder-1" {
		t.Fatalf("expected meta get hyphae.handle=builder-1, got rc=%d val=%q", rc, val)
	}

	// 5. `liv hook claude session-start` injects builder.md + hyphae.handle & binds session_id.
	hookStdin := []byte(`{"session_id":"sess-cli-99","cwd":"` + ws + `","source":"startup"}`)
	rc, hookOut := captureRunStdout(t, []string{"hook", "claude", "session-start"}, hookStdin)
	if rc != 0 || !strings.Contains(hookOut, "Run unit tests before commit.") || !strings.Contains(hookOut, "hyphae.handle=builder-1") {
		t.Fatalf("unexpected hook output (rc=%d): %s", rc, hookOut)
	}
	// Dedup on steady-state user-prompt-submit returns `{}`.
	if rc, dedupOut := captureRunStdout(t, []string{"hook", "claude", "user-prompt-submit"}, hookStdin); rc != 0 || dedupOut != "{}" {
		t.Fatalf("expected deduped user-prompt-submit {}, got rc=%d out=%q", rc, dedupOut)
	}

	// 6. `liv id handoff write/show/clear` works cleanly.
	if rc, _ := captureRunStdout(t, []string{"id", "handoff", "write", "--stdin"}, []byte("Next step: deploy.")); rc != 0 {
		t.Fatalf("handoff write failed: rc=%d", rc)
	}
	if rc, ho := captureRunStdout(t, []string{"id", "handoff", "show"}, nil); rc != 0 || ho != "Next step: deploy." {
		t.Fatalf("unexpected handoff show: rc=%d out=%q", rc, ho)
	}
	if rc, _ := captureRunStdout(t, []string{"id", "handoff", "clear"}, nil); rc != 0 {
		t.Fatalf("handoff clear failed: rc=%d", rc)
	}
}
