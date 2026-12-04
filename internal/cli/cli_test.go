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

	"github.com/bowd/livery/internal/herdr"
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

func TestSimplifiedCLISurfaceAndRemovedCommands(t *testing.T) {
	removed := []string{
		"run", "list", "ls", "show", "dry-run", "login", "group",
		"status", "secrets", "drift", "audit", "onboard", "matrix",
		"migrate", "promote", "herdr", "install", "harnesses", "skillshare",
		"context", "sources",
		"update-harnesses", "upgrade-harnesses", "update-skillshare", "upgrade-skillshare",
	}
	for _, cmd := range removed {
		if rc := Run([]string{cmd}); rc != 2 {
			t.Fatalf("expected removed top-level command %q to exit 2, got %d", cmd, rc)
		}
	}

	if rc := Run([]string{"--help"}); rc != 0 {
		t.Fatalf("expected `liv --help` to exit 0, got %d", rc)
	}
	if rc := Run([]string{"update", "--help"}); rc != 0 {
		t.Fatalf("expected `liv update --help` to exit 0, got %d", rc)
	}
	if rc := Run([]string{"update", "bogus"}); rc != 2 {
		t.Fatalf("expected `liv update bogus` to exit 2, got %d", rc)
	}
	if rc := Run([]string{"update", "--check", "bogus"}); rc != 2 {
		t.Fatalf("expected `liv update --check bogus` to exit 2, got %d", rc)
	}
	if rc := Run([]string{"agent", "--help"}); rc != 0 {
		t.Fatalf("expected `liv agent --help` to exit 0, got %d", rc)
	}
	if rc := Run([]string{"agent", "bogus"}); rc != 2 {
		t.Fatalf("expected `liv agent bogus` to exit 2, got %d", rc)
	}
	if rc := Run([]string{"profile", "--help"}); rc != 0 {
		t.Fatalf("expected `liv profile --help` to exit 0, got %d", rc)
	}
	if rc, out := captureStdout(t, func() int { return Run([]string{"profile", "list", "--json"}) }); rc != 0 || !strings.HasPrefix(strings.TrimSpace(out), "[") {
		t.Fatalf("expected `liv profile list --json` array, got rc=%d out=%q", rc, out)
	}
	if rc, out := captureStdout(t, func() int { return Run([]string{"profile", "group", "list", "--json"}) }); rc != 0 || !strings.HasPrefix(strings.TrimSpace(out), "[") {
		t.Fatalf("expected `liv profile group list --json` array, got rc=%d out=%q", rc, out)
	}
	if rc := Run([]string{"secret", "--help"}); rc != 0 {
		t.Fatalf("expected `liv secret --help` to exit 0, got %d", rc)
	}
	if herdr.HasEmbeddedMods {
		if rc, out := captureStdout(t, func() int { return Run([]string{"apps", "herdr", "checksum", "--json"}) }); rc != 0 || !strings.Contains(out, `"bundle_sha256"`) {
			t.Fatalf("expected `liv apps herdr checksum --json`, got rc=%d out=%q", rc, out)
		}
	}
	for _, removedAppSub := range [][]string{
		{"apps", "herdr", "set"},
		{"apps", "herdr", "rm"},
		{"apps", "t3", "edit"},
		{"apps", "t3", "rm"},
		{"apps", "openclaw", "set-mcp"},
		{"apps", "openclaw", "rm-mcp"},
		{"apps", "openclaw", "set-plugin"},
		{"apps", "openclaw", "create-profile"},
	} {
		if rc := Run(removedAppSub); rc != 2 {
			t.Fatalf("expected removed apps subcommand %v to exit 2, got %d", removedAppSub, rc)
		}
	}
	if rc, out := captureStdout(t, func() int { return Run([]string{"doctor", "--local", "--json"}) }); rc != 0 || !strings.Contains(out, `"secrets_backend"`) {
		t.Fatalf("expected `liv doctor --local --json`, got rc=%d out=%q", rc, out)
	}
	if rc, out := captureStdout(t, func() int { return Run([]string{"claude", "--dry-run", "--role", "builder"}) }); rc != 0 || !strings.Contains(out, `"identity"`) || !strings.Contains(out, `"builder"`) {
		t.Fatalf("expected `liv claude --dry-run --role builder` JSON with identity, got rc=%d out=%q", rc, out)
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

	// `liv source promote team skill:my-tool --json --repo <local>`
	rc, out = captureStdout(t, func() int {
		return Run([]string{"source", "promote", "team", "skill:my-tool", "--json", "--repo", local})
	})
	if rc != 0 || !strings.Contains(out, `"branch": "livery/promote-skill-my-tool"`) {
		t.Fatalf("source promote = (rc=%d, %s)", rc, out)
	}
}

func TestEnvListShowEditCLI(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("LIVERY_CONTEXT", "")
	root := t.TempDir()
	inv := `[defaults]
provider_prompt_files = { claude = "~/.claude/CLAUDE.md", codex = "~/.codex/AGENTS.md" }
skillshare_root = "~/.local/share/livery/skillshare"
skillshare_mode = "merge"
skillshare_git_remote = "https://example.com/org/skills.git"

[[target]]
id = "dev@macbook"
ssh = "local"
providers = ["claude", "codex"]
profiles = ["base"]

[[target]]
id = "ops@box"
ssh = "ops@box"
providers = ["claude", "codex"]
profiles = ["base"]
`
	if err := os.WriteFile(filepath.Join(root, "inventory.toml"), []byte(inv), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "profiles"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"base", "workstation"} {
		if err := os.WriteFile(filepath.Join(root, "profiles", p+".toml"), []byte("id = \""+p+"\"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(root, "launchers"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "launchers", "claude-gateway.toml"), []byte("id = \"claude-gateway\"\nharness = \"claude\"\nprofile = \"gateway\"\nauth_mode = \"oauth\"\nmode = \"direct\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "launchers", "codex-gateway.toml"), []byte("id = \"codex-gateway\"\nharness = \"codex\"\nprofile = \"gateway\"\nauth_mode = \"oauth\"\nmode = \"direct\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. `liv env` (default = ls) & `liv env ls --json`
	rc, out := captureStdout(t, func() int { return Run([]string{"env", "ls", "--json", "--repo", root}) })
	if rc != 0 || !strings.Contains(out, `"id": "ops@box"`) || !strings.Contains(out, `"env/ops-box"`) {
		t.Fatalf("env ls --json = (rc=%d, %s)", rc, out)
	}

	// 2. `liv env show ops@box --json` (id BEFORE flags!)
	rc, out = captureStdout(t, func() int { return Run([]string{"env", "show", "ops@box", "--json", "--repo", root}) })
	if rc != 0 || !strings.Contains(out, `"ssh": "ops@box"`) || !strings.Contains(out, `"skillshare_git_explicit": false`) {
		t.Fatalf("env show = (rc=%d, %s)", rc, out)
	}

	// 3. `liv env edit ops@box ...` (update ssh, profiles, targets, mode, git-remote opt-out, default-launcher, install-harnesses)
	rc, out = captureStdout(t, func() int {
		return Run([]string{
			"env", "edit", "ops@box",
			"--ssh", "ops@box-new",
			"--add-profile", "workstation",
			"--targets", "claude,codex,opencode",
			"--mode", "copy",
			"--git-remote", "none",
			"--default-launcher", "claude=claude-gateway,codex=codex-gateway",
			"--install-harnesses", "true",
			"--roles", "server,prod",
			"--repo", root,
			"--json",
		})
	})
	if rc != 0 || !strings.Contains(out, `"ok": true`) {
		t.Fatalf("env edit = (rc=%d, %s)", rc, out)
	}

	// 4. Verify via `liv env show ops@box --json`
	rc, out = captureStdout(t, func() int { return Run([]string{"env", "show", "ops@box", "--json", "--repo", root}) })
	if rc != 0 {
		t.Fatalf("env show after edit rc=%d", rc)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("decode env show json: %v\n%s", err, out)
	}
	if doc["ssh"] != "ops@box-new" || doc["skillshare_mode"] != "copy" || doc["install_harnesses"] != true || doc["skillshare_git_remote"] != "" || doc["skillshare_git_explicit"] != true {
		t.Fatalf("unexpected edited env doc: %+v", doc)
	}
	dls, _ := doc["herdr_default_launchers"].(map[string]any)
	if dls["claude"] != "claude-gateway" || dls["codex"] != "codex-gateway" {
		t.Fatalf("unexpected herdr_default_launchers: %+v", dls)
	}
	// Verify env-overrides/ops@box.yaml was kept in lockstep too!
	ovBytes, err := os.ReadFile(filepath.Join(root, "env-overrides", "ops@box.yaml"))
	if err != nil || !strings.Contains(string(ovBytes), "opencode") || !strings.Contains(string(ovBytes), "mode: copy") {
		t.Fatalf("expected env-overrides/ops@box.yaml synced, err=%v content=%s", err, string(ovBytes))
	}

	// 5. `--rm-profile` + `--git-remote inherit` + `--default-launcher inherit`
	rc, _ = captureStdout(t, func() int {
		return Run([]string{
			"env", "edit", "ops@box",
			"--rm-profile", "workstation",
			"--git-remote", "inherit",
			"--default-launcher", "inherit",
			"--repo", root,
		})
	})
	if rc != 0 {
		t.Fatalf("env edit inherit rc=%d", rc)
	}
	rc, out = captureStdout(t, func() int { return Run([]string{"env", "show", "ops@box", "--json", "--repo", root}) })
	if rc != 0 || !strings.Contains(out, `"skillshare_git_remote": "https://example.com/org/skills.git"`) || !strings.Contains(out, `"skillshare_git_explicit": false`) {
		t.Fatalf("expected git remote inherited back, got rc=%d out=%s", rc, out)
	}
}
