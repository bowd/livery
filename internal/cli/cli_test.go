package cli

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/bowd/livery/internal/model"
)

func captureStdout(t *testing.T, fn func() int) (int, string) {
	t.Helper()
	orig := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	rc := fn()
	_ = w.Close()
	os.Stdout = orig
	var buf bytes.Buffer
	_, _ = io.Copy(&buf, r)
	_ = r.Close()
	return rc, buf.String()
}

func makeMinimalRepo(t *testing.T, targetID string) string {
	t.Helper()
	dir := t.TempDir()
	inv := `[defaults]
provider_prompt_files = { claude = "~/.claude/CLAUDE.md", codex = "~/.codex/AGENTS.md" }
skillshare_root = "~/.local/share/livery/skillshare"
skillshare_mode = "merge"

[[target]]
id = "` + targetID + `"
ssh = "local"
providers = ["claude", "codex"]
profiles = []
`
	if err := os.WriteFile(filepath.Join(dir, "inventory.toml"), []byte(inv), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestUpdateCommandAndRemovedAliases(t *testing.T) {
	for _, removed := range []string{"update-harnesses", "upgrade-harnesses", "update-skillshare", "upgrade-skillshare"} {
		if rc := Run([]string{removed}); rc != 2 {
			t.Fatalf("expected removed alias %q to exit 2, got %d", removed, rc)
		}
	}
	if rc := Run([]string{"update", "--help"}); rc != 0 {
		t.Fatalf("expected `liv update --help` to exit 0, got %d", rc)
	}
	if rc := Run([]string{"update", "bogus"}); rc != 2 {
		t.Fatalf("expected `liv update bogus` to exit 2, got %d", rc)
	}
}

func TestGlobalContextFlagDoesNotStealHarnessFlags(t *testing.T) {
	// 1. Harness launch with `-c` AFTER harness/profile MUST NOT consume `-c`
	ctx, rest, err := extractGlobalContext([]string{"claude", "gateway", "-c", "foo", "--resume"})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if ctx != "" {
		t.Fatalf("expected empty context, got %q", ctx)
	}
	wantRest := []string{"claude", "gateway", "-c", "foo", "--resume"}
	if !reflect.DeepEqual(rest, wantRest) {
		t.Fatalf("rest = %v, want %v", rest, wantRest)
	}

	// 2. Prefix `-c team` BEFORE harness launch strips ONLY prefix, preserving trailing `-c foo`!
	ctx, rest, err = extractGlobalContext([]string{"-c", "team", "claude", "gateway", "-c", "foo"})
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if ctx != "team" {
		t.Fatalf("ctx = %q, want team", ctx)
	}
	if !reflect.DeepEqual(rest, []string{"claude", "gateway", "-c", "foo"}) {
		t.Fatalf("rest = %v", rest)
	}

	// 3. `--context=team` before control-plane command
	ctx, rest, err = extractGlobalContext([]string{"--context=team", "plan", "--target", "ops@box"})
	if err != nil || ctx != "team" || !reflect.DeepEqual(rest, []string{"plan", "--target", "ops@box"}) {
		t.Fatalf("got (%q, %v, %v)", ctx, rest, err)
	}

	// 4. Missing value returns error
	if _, _, err := extractGlobalContext([]string{"-c"}); err == nil {
		t.Fatalf("expected error for bare -c")
	}
}

func TestCtxCLICommandsAndPrefixRouting(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("LIVERY_CONTEXT", "")
	t.Setenv("LIVERY_HOME", "")
	t.Setenv("LIVERY_REPO", "")

	personalDir := makeMinimalRepo(t, "dev@personal")
	teamDir := makeMinimalRepo(t, "dev@team")

	// Add personal & team contexts (testing flags after positional args!)
	if rc := Run([]string{"ctx", "add", "personal", personalDir, "--description", "Personal workstation", "--use"}); rc != 0 {
		t.Fatalf("ctx add personal rc=%d", rc)
	}
	if rc := Run([]string{"ctx", "add", "team", teamDir, "--description", "Shared team"}); rc != 0 {
		t.Fatalf("ctx add team rc=%d", rc)
	}

	// `liv ctx show` -> personalDir
	rc, out := captureStdout(t, func() int { return Run([]string{"ctx", "show"}) })
	if rc != 0 || strings.TrimSpace(out) != personalDir {
		t.Fatalf("ctx show = (rc=%d, %q), want %q", rc, strings.TrimSpace(out), personalDir)
	}

	// `liv -c team ctx show` -> teamDir (without mutating persistent current!)
	rc, out = captureStdout(t, func() int { return Run([]string{"-c", "team", "ctx", "show"}) })
	if rc != 0 || strings.TrimSpace(out) != teamDir {
		t.Fatalf("-c team ctx show = (rc=%d, %q), want %q", rc, strings.TrimSpace(out), teamDir)
	}

	// `liv --context team check` works via prefix context!
	rc, out = captureStdout(t, func() int { return Run([]string{"--context", "team", "check"}) })
	if rc != 0 || !strings.Contains(out, "check: ok") {
		t.Fatalf("--context team check = (rc=%d, %q)", rc, out)
	}

	// `liv ctx use team` switches persistent active context
	if rc := Run([]string{"ctx", "use", "team"}); rc != 0 {
		t.Fatalf("ctx use team rc=%d", rc)
	}
	rc, out = captureStdout(t, func() int { return Run([]string{"ctx", "list", "--json"}) })
	if rc != 0 {
		t.Fatalf("ctx list --json rc=%d", rc)
	}
	var listDoc struct {
		Current    string              `json:"current"`
		ActiveRepo string              `json:"active_repo"`
		Contexts   []model.ContextInfo `json:"contexts"`
	}
	if err := json.Unmarshal([]byte(out), &listDoc); err != nil {
		t.Fatalf("decode ctx list JSON: %v\n%s", err, out)
	}
	if listDoc.Current != "team" || listDoc.ActiveRepo != teamDir || len(listDoc.Contexts) != 2 {
		t.Fatalf("unexpected ctx list JSON: %+v", listDoc)
	}

	// `liv ctx rm team` falls back to personal
	if rc := Run([]string{"ctx", "rm", "team"}); rc != 0 {
		t.Fatalf("ctx rm team rc=%d", rc)
	}
	rc, out = captureStdout(t, func() int { return Run([]string{"ctx", "show"}) })
	if rc != 0 || strings.TrimSpace(out) != personalDir {
		t.Fatalf("ctx show after rm = (rc=%d, %q), want %q", rc, strings.TrimSpace(out), personalDir)
	}
}

func TestSourceAndPromoteCLI(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("LIVERY_CONTEXT", "")

	// Create local-path git upstream repo
	upstream := t.TempDir()
	runGit := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", upstream}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	runGit("init", "-b", "main")
	runGit("config", "user.name", "Test User")
	runGit("config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(upstream, "README.md"), []byte("# Team Repo\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit("add", "-A")
	runGit("commit", "-m", "Init")

	// Create personal repo mounting upstream + a local skill to promote
	local := t.TempDir()
	inv := `[defaults]
skillshare_root = "~/.local/share/livery/skillshare"
skillshare_mode = "merge"

[sources.team]
repo = ` + model.TomlScalar(upstream) + `

[[target]]
id = "dev@macbook"
ssh = "local"
providers = ["claude", "codex"]
profiles = []
`
	if err := os.WriteFile(filepath.Join(local, "inventory.toml"), []byte(inv), 0o644); err != nil {
		t.Fatal(err)
	}
	skDir := filepath.Join(local, "catalog", "skillshare", "skills", "my-tool")
	if err := os.MkdirAll(skDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(skDir, "SKILL.md"), []byte("---\ndescription: My tool\n---\n# My Tool\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// `liv source list --json`
	rc, out := captureStdout(t, func() int { return Run([]string{"source", "list", "--json", "--repo", local}) })
	if rc != 0 || !strings.Contains(out, `"name": "team"`) {
		t.Fatalf("source list = (rc=%d, %s)", rc, out)
	}

	// `liv source sync --json`
	rc, out = captureStdout(t, func() int { return Run([]string{"source", "sync", "--json", "--repo", local}) })
	if rc != 0 || !strings.Contains(out, `"ok": true`) {
		t.Fatalf("source sync = (rc=%d, %s)", rc, out)
	}

	// `liv promote team skill:my-tool --json --repo <local>`
	rc, out = captureStdout(t, func() int { return Run([]string{"promote", "team", "skill:my-tool", "--json", "--repo", local}) })
	if rc != 0 || !strings.Contains(out, `"branch": "livery/promote-skill-my-tool"`) {
		t.Fatalf("promote = (rc=%d, %s)", rc, out)
	}
}
