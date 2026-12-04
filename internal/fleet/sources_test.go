package fleet

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bowd/livery/internal/model"
	"github.com/bowd/livery/internal/render"
)

func mustRunGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	full := args
	if dir != "" {
		full = append([]string{"-C", dir}, args...)
	}
	cmd := exec.Command("git", full...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s failed: %v\n%s", strings.Join(args, " "), err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func mustWriteTestFile(t *testing.T, root, rel, content string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestBareGitSourceSyncMergedRenderAndPromote(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	// 1. Create a bare remote git repo ("team-upstream.git") with initial main branch
	bareRepo := filepath.Join(t.TempDir(), "team-upstream.git")
	mustRunGit(t, "", "init", "--bare", "-b", "main", bareRepo)

	seedDir := t.TempDir()
	mustRunGit(t, "", "clone", bareRepo, seedDir)
	mustRunGit(t, seedDir, "config", "user.name", "Test Bot")
	mustRunGit(t, seedDir, "config", "user.email", "test@example.com")
	mustRunGit(t, seedDir, "checkout", "-B", "main")

	mustWriteTestFile(t, seedDir, "prompts/fragments/safety/org-policy.md", `+++
id = "safety/org-policy"
providers = ["claude", "codex"]
scope = "user"
why = "Mandatory org safety policy"
+++
Always verify security boundaries before merging.
`)
	mustWriteTestFile(t, seedDir, "prompts/fragments/style/team-guide.md", `+++
id = "style/team-guide"
providers = ["claude", "codex"]
scope = "user"
why = "Team engineering conventions"
+++
Follow shared team conventions.
`)
	mustWriteTestFile(t, seedDir, "catalog/skillshare/skills/team-review/SKILL.md", "---\ndescription: Team code review skill\n---\n# Team Review\n")
	mustWriteTestFile(t, seedDir, "catalog/skillshare/config.yaml", `mode: merge
targets: {}
mcp:
  servers:
    team-wiki:
      url: https://wiki.team.example/mcp
      targets: []
hooks:
  entries:
    org-security-lint:
      description: Security pre-commit hook
      bindings:
        claude:
          events:
            PreToolUse:
              - hooks:
                  - type: command
                    command: echo org-security-ok
`)
	mustRunGit(t, seedDir, "add", "-A")
	mustRunGit(t, seedDir, "commit", "-m", "Initial team catalog")
	mustRunGit(t, seedDir, "push", "-u", "origin", "main")
	initialMainSHA := mustRunGit(t, bareRepo, "rev-parse", "refs/heads/main")

	// 2. Create local personal repo pointing [sources.team] at file://<bareRepo>
	personal := t.TempDir()
	mustWriteTestFile(t, personal, "inventory.toml", `
[defaults]
provider_prompt_files = { claude = "~/.claude/CLAUDE.md", codex = "~/.codex/AGENTS.md" }
skillshare_root = "~/.local/share/livery/skillshare"
skillshare_mode = "merge"

[sources.team]
repo = `+model.TomlScalar("file://"+bareRepo)+`
branch = "main"
locked = ["hook:org-security-*", "fragment:safety/*"]

[[target]]
id = "dev@macbook"
ssh = "local"
providers = ["claude", "codex"]
profiles = ["personal-base"]
add = ["skill:local-helper", "skill:team-review", "mcp:local-notes", "mcp:team-wiki"]
`)
	mustWriteTestFile(t, personal, "profiles/personal-base.toml", `id = "personal-base"
description = "Personal baseline"
extends = []

[prompt]
fragments = ["style/personal-rule", "style/team-guide"]
`)
	mustWriteTestFile(t, personal, "prompts/fragments/style/personal-rule.md", `+++
id = "style/personal-rule"
providers = ["claude", "codex"]
scope = "user"
why = "Personal preference"
+++
Keep commits small and focused.
`)
	mustWriteTestFile(t, personal, "catalog/skillshare/skills/local-helper/SKILL.md", "---\ndescription: Local helper skill\n---\n# Local Helper\n")
	mustWriteTestFile(t, personal, "catalog/skillshare/config.yaml", `mode: merge
targets: {}
mcp:
  servers:
    local-notes:
      command: notes-mcp
      targets: []
`)

	// 3. Before SyncSources: LoadRepo succeeds offline with a clear warning (no network hang)
	repoBefore, err := model.LoadRepo(personal)
	if err != nil {
		t.Fatalf("LoadRepo before sync: %v", err)
	}
	if len(repoBefore.SourceWarnings) != 1 || repoBefore.Sources[0].Available {
		t.Fatalf("expected uncached source warning before sync, got sources=%+v warnings=%v", repoBefore.Sources, repoBefore.SourceWarnings)
	}

	// 4. SyncSources clones shallowly into XDG_STATE_HOME/livery/sources/team
	syncRes := SyncSources(repoBefore)
	if len(syncRes) != 1 || !syncRes[0].OK || syncRes[0].Status != "cloned" {
		t.Fatalf("SyncSources initial = %+v", syncRes)
	}

	// 5. Reload repo & render target -> ONE merged output combining local + upstream!
	repo, err := model.LoadRepo(personal)
	if err != nil {
		t.Fatalf("LoadRepo after sync: %v", err)
	}
	if errs := model.CheckRepo(personal); len(errs) > 0 {
		t.Fatalf("CheckRepo after sync failed: %v", errs)
	}
	tgt, _ := repo.Target("dev@macbook")
	rend, err := render.RenderTarget(repo, tgt)
	if err != nil {
		t.Fatalf("RenderTarget: %v", err)
	}

	var claudeMD, agentsMD, ssCfg string
	skillItems := map[string]bool{}
	for _, it := range rend.Items {
		switch it.Path {
		case "~/.claude/CLAUDE.md":
			claudeMD = string(it.Content)
		case "~/.codex/AGENTS.md":
			agentsMD = string(it.Content)
		case "~/.local/share/livery/skillshare/config.yaml":
			ssCfg = string(it.Content)
		}
		if it.Role == "skillshare-skill" {
			skillItems[it.Skill] = true
		}
	}
	for _, want := range []string{"Keep commits small and focused.", "Follow shared team conventions.", "Always verify security boundaries before merging."} {
		if !strings.Contains(claudeMD, want) {
			t.Fatalf("merged CLAUDE.md missing %q:\n%s", want, claudeMD)
		}
		if !strings.Contains(agentsMD, want) {
			t.Fatalf("merged AGENTS.md missing %q:\n%s", want, agentsMD)
		}
	}
	for _, want := range []string{"local-notes:", "team-wiki:", "org-security-lint:"} {
		if !strings.Contains(ssCfg, want) {
			t.Fatalf("merged skillshare config.yaml missing %q:\n%s", want, ssCfg)
		}
	}
	if !skillItems["local-helper"] || !skillItems["team-review"] {
		t.Fatalf("expected both local-helper and team-review in merged skill items, got %+v", skillItems)
	}

	// 6. Push a new commit upstream, verify SyncSources fast-forward updates cleanly
	mustWriteTestFile(t, seedDir, "catalog/skillshare/skills/team-v2/SKILL.md", "---\ndescription: New team skill\n---\n# Team V2\n")
	mustRunGit(t, seedDir, "add", "-A")
	mustRunGit(t, seedDir, "commit", "-m", "Add team-v2 skill")
	mustRunGit(t, seedDir, "push", "origin", "main")
	updatedMainSHA := mustRunGit(t, bareRepo, "rev-parse", "refs/heads/main")
	if updatedMainSHA == initialMainSHA {
		t.Fatalf("expected main SHA to advance")
	}
	syncRes2 := SyncSources(repo)
	if len(syncRes2) != 1 || !syncRes2[0].OK || syncRes2[0].Status != "updated" {
		t.Fatalf("SyncSources update = %+v", syncRes2)
	}

	// 7. PromoteToSource (local skill, no push) -> commits on feature branch without touching main!
	promSkill, err := PromoteToSource(repo, "team", "skill", "local-helper", "", false)
	if err != nil {
		t.Fatalf("PromoteToSource skill: %v", err)
	}
	if promSkill.Branch != "livery/promote-skill-local-helper" || promSkill.Commit == "" || promSkill.Pushed {
		t.Fatalf("unexpected promote skill result: %+v", promSkill)
	}
	// Verify main in cached repo AND bare remote is untouched
	if got := mustRunGit(t, promSkill.RepoPath, "rev-parse", "refs/heads/main"); got != updatedMainSHA {
		t.Fatalf("main branch was mutated! got %s, want %s", got, updatedMainSHA)
	}
	if got := mustRunGit(t, bareRepo, "rev-parse", "refs/heads/main"); got != updatedMainSHA {
		t.Fatalf("remote main branch was mutated! got %s, want %s", got, updatedMainSHA)
	}
	// Verify promoted file exists on the new branch commit
	shown := mustRunGit(t, promSkill.RepoPath, "show", promSkill.Branch+":catalog/skillshare/skills/local-helper/SKILL.md")
	if !strings.Contains(shown, "# Local Helper") {
		t.Fatalf("expected promoted skill on branch %s, got %q", promSkill.Branch, shown)
	}

	// 8. PromoteToSource (fragment, with push=true) -> pushes feature branch to bare remote, main still untouched!
	promFrag, err := PromoteToSource(repo, "team", "fragment", "style/personal-rule", "", true)
	if err != nil {
		t.Fatalf("PromoteToSource fragment push: %v", err)
	}
	if !promFrag.Pushed || promFrag.Branch != "livery/promote-fragment-style-personal-rule" {
		t.Fatalf("unexpected promote fragment result: %+v", promFrag)
	}
	// Verify remote has the feature branch and main is STILL untouched!
	if got := mustRunGit(t, bareRepo, "rev-parse", "refs/heads/main"); got != updatedMainSHA {
		t.Fatalf("remote main was mutated after push! got %s, want %s", got, updatedMainSHA)
	}
	if _, err := exec.Command("git", "-C", bareRepo, "rev-parse", "--verify", "refs/heads/"+promFrag.Branch).CombinedOutput(); err != nil {
		t.Fatalf("expected promoted branch %s on bare remote: %v", promFrag.Branch, err)
	}

	// 9. PromoteToSource (MCP) & protected branch refusal
	if _, err := PromoteToSource(repo, "team", "mcp", "local-notes", "main", false); err == nil || !strings.Contains(err.Error(), "protected branch") {
		t.Fatalf("expected refusal to promote directly onto main, got %v", err)
	}
	promMCP, err := PromoteToSource(repo, "team", "mcp", "local-notes", "feat/add-notes-mcp", false)
	if err != nil {
		t.Fatalf("PromoteToSource mcp: %v", err)
	}
	cfgOnBranch := mustRunGit(t, promMCP.RepoPath, "show", "feat/add-notes-mcp:catalog/skillshare/config.yaml")
	if !strings.Contains(cfgOnBranch, "local-notes:") || !strings.Contains(cfgOnBranch, "team-wiki:") {
		t.Fatalf("expected merged catalog config.yaml on promoted branch:\n%s", cfgOnBranch)
	}
}
