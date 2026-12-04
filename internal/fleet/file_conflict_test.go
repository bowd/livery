package fleet

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bowd/livery/internal/model"
)

func TestSurgicalFileDiffPullSkipAndUntrack(t *testing.T) {
	tmp := t.TempDir()
	repoRoot := filepath.Join(tmp, "repo")
	fakeHome := filepath.Join(tmp, "home")
	projDir := filepath.Join(fakeHome, "agents", "admin")
	if err := os.MkdirAll(projDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repoRoot, "profiles"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repoRoot, "prompts", "fragments", "core"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoRoot, "prompts", "fragments", "core", "base.md"), []byte("+++\nid = \"core/base\"\nproviders = [\"claude\"]\nscope = \"user\"\nwhy = \"test\"\nsince = \"2026-01-01\"\n+++\nLocal prompt v1.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoRoot, "profiles", "base.toml"), []byte("description = \"base\"\n[prompt]\nfragments = [\"core/base\"]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	inv := `
[defaults.provider_prompt_files]
claude = "~/.claude/CLAUDE.md"

[[target]]
id = "dev@local"
ssh = "local"
home = "` + fakeHome + `"
providers = ["claude"]
profiles = ["base"]
skillshare_manage_hooks = false
`
	if err := os.WriteFile(filepath.Join(repoRoot, "inventory.toml"), []byte(inv), 0o644); err != nil {
		t.Fatal(err)
	}

	// Create overlay with AGENTS.md & CLAUDE.md
	if err := SaveOverlaySpec(repoRoot, "dev@local", "admin", projDir, "admin notes", true, nil, nil, []string{"AGENTS.md", "CLAUDE.md"}); err != nil {
		t.Fatalf("SaveOverlaySpec: %v", err)
	}
	if err := SaveOverlayFileContent(repoRoot, "dev@local", "admin", "AGENTS.md", "# Admin v1\n"); err != nil {
		t.Fatalf("SaveOverlayFileContent AGENTS: %v", err)
	}
	if err := SaveOverlayFileContent(repoRoot, "dev@local", "admin", "CLAUDE.md", "@AGENTS.md\n"); err != nil {
		t.Fatalf("SaveOverlayFileContent CLAUDE: %v", err)
	}

	// Initial seed + fake lock (matching what SyncTarget writes)
	repo, err := model.LoadRepo(repoRoot)
	if err != nil {
		t.Fatalf("LoadRepo: %v", err)
	}
	tgt := repo.Targets[0]
	agentsHostPath := filepath.Join(projDir, "AGENTS.md")
	claudeHostPath := filepath.Join(projDir, "CLAUDE.md")
	if err := os.WriteFile(agentsHostPath, []byte("# Admin v1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(claudeHostPath, []byte("<!-- Managed by livery (commit abc; projects/dev@local/admin/CLAUDE.md). Edit it there; changes here are overwritten. -->\n@AGENTS.md\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := saveLockAll(repoRoot, map[string]*model.LockTarget{
		"dev@local": {
			Commit: "c1",
			Items: []model.LockEntry{
				{Target: "dev@local", Path: agentsHostPath, Kind: "file", Role: "overlay", SHA256: sha256BytesHex([]byte("# Admin v1\n"))},
				{Target: "dev@local", Path: claudeHostPath, Kind: "file", Role: "overlay", SHA256: sha256BytesHex([]byte("<!-- Managed by livery (commit abc; projects/dev@local/admin/CLAUDE.md). Edit it there; changes here are overwritten. -->\n@AGENTS.md\n"))},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	// Simulate: (a) host edited AGENTS.md, AND (b) user edited local prompt fragment core/base.md
	if err := os.WriteFile(agentsHostPath, []byte("# Admin edited on host\nNew host line.\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repoRoot, "prompts", "fragments", "core", "base.md"), []byte("+++\nid = \"core/base\"\nproviders = [\"claude\"]\nscope = \"user\"\nwhy = \"test\"\nsince = \"2026-01-01\"\n+++\nLocal prompt v2.\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	repo, _ = model.LoadRepo(repoRoot)
	tgt = repo.Targets[0]

	// 1. DiffTargetFile returns both sides cleanly and marks overlay file CanPull=true
	diff, err := DiffTargetFile(repo, tgt, agentsHostPath)
	if err != nil {
		t.Fatalf("DiffTargetFile: %v", err)
	}
	if !diff.CanPull || diff.SourcePath != "projects/dev@local/admin/AGENTS.md" || !strings.Contains(diff.HostContent, "New host line.") || !strings.Contains(diff.RepoContent, "# Admin v1") {
		t.Fatalf("unexpected diff: %+v", diff)
	}

	// 2. PlanTargetWithOptions with SkipPaths skips AGENTS.md without blocking other files
	tpSkip := PlanTargetWithOptions(repo, tgt, PlanOptions{SkipPaths: map[string]bool{agentsHostPath: true}})
	if len(tpSkip.By("!")) != 0 {
		t.Fatalf("expected 0 blocked conflicts when AGENTS.md is skipped, got: %+v", tpSkip.By("!"))
	}

	// 3. Surgical PullTargetFile pulls ONLY AGENTS.md and does NOT touch local prompt v2
	pr, err := PullTargetFile(repo, tgt, agentsHostPath)
	if err != nil {
		t.Fatalf("PullTargetFile: %v", err)
	}
	if pr.SourcePath != "projects/dev@local/admin/AGENTS.md" {
		t.Fatalf("unexpected pull result: %+v", pr)
	}
	gotOverlay, _ := os.ReadFile(filepath.Join(repoRoot, "projects", "dev@local", "admin", "AGENTS.md"))
	if string(gotOverlay) != "# Admin edited on host\nNew host line.\n" {
		t.Fatalf("overlay AGENTS.md not updated: %q", string(gotOverlay))
	}
	gotPrompt, _ := os.ReadFile(filepath.Join(repoRoot, "prompts", "fragments", "core", "base.md"))
	if !strings.Contains(string(gotPrompt), "Local prompt v2.") {
		t.Fatalf("local prompt fragment was unexpectedly modified: %q", string(gotPrompt))
	}

	// 4. UntrackOverlayFile stops tracking AGENTS.md without scheduling deletion (`-`) of host file
	if err := UntrackOverlayFile(repoRoot, "dev@local", "admin", "AGENTS.md"); err != nil {
		t.Fatalf("UntrackOverlayFile: %v", err)
	}
	repo2, err := model.LoadRepo(repoRoot)
	if err != nil {
		t.Fatal(err)
	}
	tpAfter := PlanTarget(repo2, repo2.Targets[0])
	for _, c := range tpAfter.Changes {
		if c.Path == agentsHostPath {
			t.Fatalf("expected untracked AGENTS.md to produce no plan change/deletion, got: %+v", c)
		}
	}
}
