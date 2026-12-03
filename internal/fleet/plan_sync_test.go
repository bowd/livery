package fleet

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bowd/livery/internal/model"
	"github.com/bowd/livery/internal/remote"
	"github.com/bowd/livery/internal/skillshare"
)

func writeStubSkillshare(t *testing.T, dir string) string {
	t.Helper()
	bin := filepath.Join(dir, "skillshare")
	script := `#!/bin/sh
case "$1" in
  --version) echo "skillshare 0.99.0-test" ;;
  diff) echo '{"targets":[]}' ;;
  sync) echo '{"ok":true}' ;;
  *) echo '{}' ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin
}

func runGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s failed: %v\n%s", args, dir, err, string(out))
	}
	return strings.TrimSpace(string(out))
}

func setupSyncTestTarget(t *testing.T) (*model.Repo, *model.Target, string) {
	t.Helper()
	repoRoot := copyDemoRepoForFleetTest(t)
	if err := skillshare.EnsureCatalogInitialized(repoRoot); err != nil {
		t.Fatal(err)
	}
	fakeHome := t.TempDir()
	binDir := filepath.Join(t.TempDir(), "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	stubSS := writeStubSkillshare(t, binDir)

	repo, err := model.LoadRepo(repoRoot)
	if err != nil {
		t.Fatalf("LoadRepo: %v", err)
	}
	tgt, err := repo.Target("dev@macbook")
	if err != nil {
		t.Fatal(err)
	}
	tgt.Home = fakeHome
	tgt.SkillshareBin = stubSS
	tgt.InstallHarnesses = false
	tgt.InstallLauncherCLI = false
	return repo, tgt, fakeHome
}

func TestStrictTargetDriftGuardAndForceOverride(t *testing.T) {
	repo, tgt, fakeHome := setupSyncTestTarget(t)

	// 1. Initial sync succeeds cleanly
	tp := PlanTarget(repo, tgt)
	if tp.Error != "" {
		t.Fatalf("initial PlanTarget error: %s", tp.Error)
	}
	if len(tp.By("!")) > 0 {
		t.Fatalf("unexpected initial conflicts: %+v", tp.By("!"))
	}
	if err := SyncTarget(repo, tp, "test-c1"); err != nil {
		t.Fatalf("initial SyncTarget failed: %v", err)
	}

	// 2. Clean plan right after sync has 0 actionable & 0 blocked
	tpClean := PlanTarget(repo, tgt)
	if len(tpClean.By("!")) != 0 || len(tpClean.Actionable()) != 0 {
		t.Fatalf("expected clean plan after sync, got:\n%s", FormatPlan(tpClean))
	}

	// 3. Edit a managed file directly on target -> must block with `!` and fail SyncTarget
	claudeMD := filepath.Join(fakeHome, ".claude", "CLAUDE.md")
	if err := os.WriteFile(claudeMD, []byte("# Hand-edited directly on host\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tpDrift := PlanTarget(repo, tgt)
	blocked := tpDrift.By("!")
	if len(blocked) == 0 {
		t.Fatalf("expected managed file modification on target to block with `!`, got:\n%s", FormatPlan(tpDrift))
	}
	foundClaudeBlock := false
	for _, c := range blocked {
		if strings.HasSuffix(c.Path, ".claude/CLAUDE.md") && strings.Contains(c.Note, "modified on target since last sync") {
			foundClaudeBlock = true
		}
	}
	if !foundClaudeBlock {
		t.Fatalf("expected block note for ~/.claude/CLAUDE.md, got %+v", blocked)
	}
	if err := SyncTarget(repo, tpDrift, "test-c2"); err == nil {
		t.Fatalf("expected SyncTarget to fail on drifted target")
	}

	// 4. --force overrides drift cleanly and backs up the hand-edited file
	tpForce := PlanTargetWithOptions(repo, tgt, PlanOptions{Force: true})
	if len(tpForce.By("!")) != 0 {
		t.Fatalf("expected --force to clear conflicts, got:\n%s", FormatPlan(tpForce))
	}
	if err := SyncTargetWithOptions(repo, tpForce, "test-c2", true); err != nil {
		t.Fatalf("forced SyncTarget failed: %v", err)
	}
	// Verify backup directory was created
	backupRoot := filepath.Join(fakeHome, ".local", "share", "livery", "backup")
	entries, err := os.ReadDir(backupRoot)
	if err != nil || len(entries) == 0 {
		t.Fatalf("expected backup created under %s, got err=%v entries=%v", backupRoot, err, entries)
	}

	// 5. Controller-only update (target untouched since last sync) is NOT blocked
	fragPath := filepath.Join(repo.Root, "prompts", "fragments", "identity", "owner.md")
	origFrag, err := os.ReadFile(fragPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fragPath, append(origFrag, []byte("\nController-side update.\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	repo2, err := model.LoadRepo(repo.Root)
	if err != nil {
		t.Fatal(err)
	}
	tgt2, _ := repo2.Target("dev@macbook")
	tgt2.Home = fakeHome
	tgt2.SkillshareBin = tgt.SkillshareBin
	tgt2.InstallHarnesses = false
	tgt2.InstallLauncherCLI = false
	tpCtrl := PlanTarget(repo2, tgt2)
	if len(tpCtrl.By("!")) != 0 {
		t.Fatalf("controller-side edit should NOT block untouched target, got:\n%s", FormatPlan(tpCtrl))
	}
	if err := SyncTarget(repo2, tpCtrl, "test-c3"); err != nil {
		t.Fatalf("controller-side SyncTarget failed: %v", err)
	}

	// 6. Unexpected destination type (managed file replaced with directory) blocks with `!`
	if err := os.Remove(claudeMD); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(claudeMD, 0o755); err != nil {
		t.Fatal(err)
	}
	tpType := PlanTarget(repo2, tgt2)
	foundTypeBlock := false
	for _, c := range tpType.By("!") {
		if strings.HasSuffix(c.Path, ".claude/CLAUDE.md") && strings.Contains(c.Note, "unexpected destination type") {
			foundTypeBlock = true
		}
	}
	if !foundTypeBlock {
		t.Fatalf("expected unexpected destination type block, got:\n%s", FormatPlan(tpType))
	}
	// Restore file so next check tests untracked local skillshare drift cleanly
	tpFix := PlanTargetWithOptions(repo2, tgt2, PlanOptions{Force: true})
	if err := SyncTargetWithOptions(repo2, tpFix, "test-c4", true); err != nil {
		t.Fatalf("forced fix failed: %v", err)
	}

	// 7. Brand-new untracked skill added directly in host's skillshare repo blocks with `!`
	hostSkillDir := filepath.Join(fakeHome, ".local", "share", "livery", "skillshare", "skills", "host-added-skill")
	if err := os.MkdirAll(hostSkillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hostSkillDir, "SKILL.md"), []byte("---\nname: host-added-skill\n---\nhi\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tpSkillDrift := PlanTarget(repo2, tgt2)
	foundGitBlock := false
	for _, c := range tpSkillDrift.By("!") {
		if c.Role == "skillshare-git" && strings.Contains(c.Note, "host-added-skill") {
			foundGitBlock = true
		}
	}
	if !foundGitBlock {
		t.Fatalf("expected skillshare-git block for untracked host skill, got:\n%s", FormatPlan(tpSkillDrift))
	}
}

func TestPerHostGitBranchBackendAndRemoteDriftGuard(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	repo, tgt, fakeHome := setupSyncTestTarget(t)

	// Create bare remote repo to act as the private fleet remote
	bareRepo := filepath.Join(t.TempDir(), "livery-fleet.git")
	if err := os.MkdirAll(bareRepo, 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, bareRepo, "init", "--bare", "-q")

	tgt.SkillshareGitRemote = bareRepo
	tgt.SkillshareBranchPrefix = "env/"
	if got := tgt.SkillshareBranch(); got != "env/dev-macbook" {
		t.Fatalf("SkillshareBranch() = %q, want env/dev-macbook", got)
	}

	// 1. Initial sync pushes per-host branch env/dev-macbook and sets upstream @{u}
	tp := PlanTarget(repo, tgt)
	if err := SyncTarget(repo, tp, "branch-c1"); err != nil {
		t.Fatalf("SyncTarget with git remote failed: %v", err)
	}

	ssDir := filepath.Join(fakeHome, ".local", "share", "livery", "skillshare")
	if cur := runGit(t, ssDir, "rev-parse", "--abbrev-ref", "HEAD"); cur != "env/dev-macbook" {
		t.Fatalf("host branch = %q, want env/dev-macbook", cur)
	}
	if up := runGit(t, ssDir, "rev-parse", "--abbrev-ref", "@{u}"); up != "origin/env/dev-macbook" {
		t.Fatalf("upstream @{u} = %q, want origin/env/dev-macbook", up)
	}
	statusOut := runGit(t, ssDir, "status", "--porcelain=v1", "--branch")
	if !strings.HasPrefix(statusOut, "## env/dev-macbook...origin/env/dev-macbook") {
		t.Fatalf("unexpected git status --porcelain=v1 --branch (Herdr mod format): %q", statusOut)
	}
	refs := runGit(t, bareRepo, "show-ref", "--heads")
	if !strings.Contains(refs, "refs/heads/env/dev-macbook") {
		t.Fatalf("bare remote missing refs/heads/env/dev-macbook: %s", refs)
	}

	// 2. Plan after branch sync is clean and reports git branch status
	tpClean := PlanTarget(repo, tgt)
	if len(tpClean.By("!")) != 0 || tpClean.HasWork() {
		t.Fatalf("expected clean plan after branch sync, got:\n%s", FormatPlan(tpClean))
	}
	joinedLines := strings.Join(tpClean.SkillshareLines, "\n")
	if !strings.Contains(joinedLines, "git branch: env/dev-macbook -> origin/env/dev-macbook") {
		t.Fatalf("expected git branch status line, got:\n%s", joinedLines)
	}

	// 3. Simulate host-side commit & push (exactly what runkids/skillshare Herdr mod does!)
	newSkill := filepath.Join(ssDir, "skills", "herdr-added")
	if err := os.MkdirAll(newSkill, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(newSkill, "SKILL.md"), []byte("---\nname: herdr-added\n---\nfrom herdr\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, ssDir, "add", "-A")
	runGit(t, ssDir, "commit", "-q", "-m", "herdr skillshare sync")
	runGit(t, ssDir, "push", "-q")

	// Plan must block because both local HEAD and origin/env/dev-macbook are ahead of livery-base
	tpAhead := PlanTarget(repo, tgt)
	blocked := tpAhead.By("!")
	if len(blocked) == 0 {
		t.Fatalf("expected block after host pushed commit to env/dev-macbook, got:\n%s", FormatPlan(tpAhead))
	}
	foundRemoteAhead := false
	for _, c := range blocked {
		if c.Role == "skillshare-git" && strings.Contains(c.Note, "remote origin/env/dev-macbook is 1 commit(s) ahead") {
			foundRemoteAhead = true
		}
	}
	if !foundRemoteAhead {
		t.Fatalf("expected remote ahead block note, got:\n%s", FormatPlan(tpAhead))
	}

	// 4. Simulate a second clone pushing a remote-only commit while host HEAD is back at livery-base
	runGit(t, ssDir, "reset", "--hard", "livery-base")
	if _, err := remote.SyncEnvSkillshareGitBranch(tgt, tgt.SkillshareRoot, "non-force-push", false); err == nil {
		t.Fatalf("expected non-force SyncEnvSkillshareGitBranch to fail when origin/env/dev-macbook has un-pulled commits")
	}
	// With force=true, it succeeds using --force-with-lease
	if _, err := remote.SyncEnvSkillshareGitBranch(tgt, tgt.SkillshareRoot, "force-push", true); err != nil {
		t.Fatalf("expected force SyncEnvSkillshareGitBranch to succeed: %v", err)
	}
}

func TestInventorySkillshareGitRemoteOptOut(t *testing.T) {
	dir := t.TempDir()
	inv := `[defaults]
skillshare_git_remote = "https://example.com/org/fleet.git"
skillshare_branch_prefix = "env/"

[[target]]
id = "alice@workstation"
ssh = "local"
providers = ["claude"]
profiles = []

[[target]]
id = "alice@airgapped"
ssh = "local"
providers = ["claude"]
profiles = []
skillshare_git_remote = ""
`
	if err := os.WriteFile(filepath.Join(dir, "inventory.toml"), []byte(inv), 0o644); err != nil {
		t.Fatal(err)
	}
	repo, err := model.LoadRepo(dir)
	if err != nil {
		t.Fatalf("LoadRepo: %v", err)
	}
	ws, _ := repo.Target("alice@workstation")
	ag, _ := repo.Target("alice@airgapped")
	if ws.SkillshareGitRemote != "https://example.com/org/fleet.git" {
		t.Fatalf("expected workstation to inherit remote, got %q", ws.SkillshareGitRemote)
	}
	if ws.SkillshareBranch() != "env/alice-workstation" {
		t.Fatalf("unexpected branch: %q", ws.SkillshareBranch())
	}
	if ag.SkillshareGitRemote != "" {
		t.Fatalf("expected explicit empty string to opt out of git remote, got %q", ag.SkillshareGitRemote)
	}
}

func TestLegacyAgentConfigSkillshareGitAutoMigration(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	repo, tgt, fakeHome := setupSyncTestTarget(t)

	// Simulate an existing host that previously synced into ~/.local/share/agent-config/skillshare
	legacyDir := filepath.Join(fakeHome, ".local", "share", "agent-config", "skillshare")
	if err := os.MkdirAll(filepath.Join(legacyDir, "skills"), 0o755); err != nil {
		t.Fatal(err)
	}
	runGit(t, legacyDir, "init", "-q")
	runGit(t, legacyDir, "config", "user.name", "livery")
	runGit(t, legacyDir, "config", "user.email", "livery@local")
	if err := os.WriteFile(filepath.Join(legacyDir, ".gitignore"), []byte(".DS_Store\nconfig.yaml\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, legacyDir, "add", "-A")
	runGit(t, legacyDir, "commit", "-q", "-m", "legacy initial commit")
	legacySHA := runGit(t, legacyDir, "rev-parse", "HEAD")

	// Now sync with default ~/.local/share/livery/skillshare -> must preserve legacy git history!
	tp := PlanTarget(repo, tgt)
	if err := SyncTarget(repo, tp, "migrate-c1"); err != nil {
		t.Fatalf("SyncTarget after legacy dir failed: %v", err)
	}
	newDir := filepath.Join(fakeHome, ".local", "share", "livery", "skillshare")
	if _, err := os.Stat(filepath.Join(newDir, ".git", "livery-base-config.yaml")); err != nil {
		t.Fatalf("expected new livery skillshare baseline snapshot: %v", err)
	}
	logOut := runGit(t, newDir, "log", "--format=%H")
	if !strings.Contains(logOut, legacySHA) {
		t.Fatalf("expected migrated git history in %s to preserve legacy commit %s, got:\n%s", newDir, legacySHA, logOut)
	}
}
