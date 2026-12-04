package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func captureRun(t *testing.T, args []string) (int, string, string) {
	t.Helper()
	origOut, origErr := os.Stdout, os.Stderr
	rOut, wOut, _ := os.Pipe()
	rErr, wErr, _ := os.Pipe()
	os.Stdout, os.Stderr = wOut, wErr

	rc := Run(args)

	_ = wOut.Close()
	_ = wErr.Close()
	os.Stdout, os.Stderr = origOut, origErr

	var outBuf, errBuf bytes.Buffer
	_, _ = io.Copy(&outBuf, rOut)
	_, _ = io.Copy(&errBuf, rErr)
	return rc, outBuf.String(), errBuf.String()
}

func TestAgentCLIPersistentCommandsWithoutHerdr(t *testing.T) {
	tmp := t.TempDir()
	repoDir := filepath.Join(tmp, "repo")
	stateDir := filepath.Join(tmp, "state")
	workDir := filepath.Join(tmp, "work")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoDir, "inventory.toml"), []byte("[[target]]\nid = \"local\"\nssh = \"local\"\nproviders = [\"claude\"]\nprofiles = []\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	t.Setenv("LIVERY_HOME", repoDir)
	t.Setenv("LIVERY_STATE_DIR", stateDir)
	t.Setenv("XDG_DATA_HOME", filepath.Join(tmp, "data"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(tmp, "cfg"))
	t.Setenv("PATH", "/usr/bin:/bin") // ensure `hc` is absent!

	// 1. Define persistent agent
	rc, out, errOut := captureRun(t, []string{
		"agent", "define", "planner",
		"--harness", "claude",
		"--role", "pm,lead",
		"--cwd", workDir,
		"--meta", "team=core",
		"--arg", "--dangerously-skip-permissions",
	})
	if rc != 0 {
		t.Fatalf("agent define rc=%d err=%s out=%s", rc, errOut, out)
	}

	// 2. Top-level shortcut `liv planner status --json`
	rc, out, errOut = captureRun(t, []string{"planner", "status", "--json"})
	if rc != 0 {
		t.Fatalf("planner status rc=%d err=%s", rc, errOut)
	}
	var st map[string]any
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		t.Fatalf("invalid status json: %v\n%s", err, out)
	}
	if st["name"] != "planner" || st["live_state"] != "stopped" || st["harness"] != "claude" {
		t.Fatalf("unexpected planner status: %+v", st)
	}

	// 3. Top-level shortcut `liv planner --dry-run`
	rc, out, errOut = captureRun(t, []string{"planner", "--dry-run"})
	if rc != 0 || !strings.Contains(out, "--dangerously-skip-permissions") {
		t.Fatalf("planner --dry-run rc=%d err=%s out=%s", rc, errOut, out)
	}

	// 4. Adopt by explicit harness + session ID (zero hc!)
	rc, out, errOut = captureRun(t, []string{
		"agent", "adopt", "01a230be-569c-7723-8a8c-0c555beee09a",
		"--as", "opsbot",
		"--harness", "codex",
		"--cwd", workDir,
		"--role", "ops",
		"--json",
	})
	if rc != 0 {
		t.Fatalf("agent adopt rc=%d err=%s out=%s", rc, errOut, out)
	}
	if !strings.Contains(out, `"mode": "direct-session"`) {
		t.Fatalf("expected direct-session mode, got: %s", out)
	}

	// 5. `liv agent ls --defined --json` lists both agents with zero hc!
	rc, out, errOut = captureRun(t, []string{"agent", "ls", "--defined", "--json"})
	if rc != 0 {
		t.Fatalf("agent ls --defined rc=%d err=%s", rc, errOut)
	}
	if !strings.Contains(out, `"planner"`) || !strings.Contains(out, `"opsbot"`) {
		t.Fatalf("expected both planner & opsbot in --defined output:\n%s", out)
	}

	// 6. Migrate opsbot with handoff file (`--no-start`)
	handoffFile := filepath.Join(tmp, "handoff.md")
	if err := os.WriteFile(handoffFile, []byte("Handoff summary for next session."), 0o644); err != nil {
		t.Fatal(err)
	}
	rc, out, errOut = captureRun(t, []string{"opsbot", "migrate", "--handoff", handoffFile, "--no-start"})
	if rc != 0 {
		t.Fatalf("opsbot migrate rc=%d err=%s out=%s", rc, errOut, out)
	}
	rc, out, _ = captureRun(t, []string{"opsbot", "status", "--json"})
	if !strings.Contains(out, `"session_count": 1`) || !strings.Contains(out, "opsbot-pending.md") {
		t.Fatalf("expected archived session + pending handoff, got:\n%s", out)
	}

	// 7. Remove agent
	rc, out, errOut = captureRun(t, []string{"agent", "rm", "planner", "--purge-state"})
	if rc != 0 {
		t.Fatalf("agent rm rc=%d err=%s out=%s", rc, errOut, out)
	}
}
