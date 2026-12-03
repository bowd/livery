package fleet

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bowd/livery/internal/model"
	"github.com/bowd/livery/internal/skillshare"
	"gopkg.in/yaml.v3"
)

func TestDriftAndBackwardSyncWhenConfigYAMLIsGitignored(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	repo, tgt, fakeHome := setupSyncTestTarget(t)

	// Seed Catalog with an MCP server and hook using `{home}` placeholders and enable them on tgt.
	catCfgPath := skillshare.CatalogConfigPath(repo.Root)
	rawCat, err := os.ReadFile(catCfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var catDoc map[string]any
	if err := yaml.Unmarshal(rawCat, &catDoc); err != nil {
		t.Fatal(err)
	}
	catDoc["mcp"] = map[string]any{
		"servers": map[string]any{
			"demo-mcp": map[string]any{
				"command": "{home}/.local/bin/demo-mcp",
				"targets": []any{},
			},
		},
	}
	catDoc["hooks"] = map[string]any{
		"entries": map[string]any{
			"demo-hook": map[string]any{
				"bindings": map[string]any{
					"claude": map[string]any{
						"events": map[string]any{
							"Stop": []any{
								map[string]any{
									"hooks": []any{
										map[string]any{
											"type":    "command",
											"command": "{home}/.local/bin/demo-hook stop",
										},
									},
								},
							},
						},
					},
				},
			},
		},
	}
	encodedCat, err := skillshare.EncodeYAML(catDoc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(catCfgPath, encodedCat, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := model.SetMatrixCell(repo.Root, "mcp", "demo-mcp", tgt.ID, true); err != nil {
		t.Fatal(err)
	}
	if _, err := model.SetMatrixCell(repo.Root, "hooks", "demo-hook", tgt.ID, true); err != nil {
		t.Fatal(err)
	}

	origStub := tgt.SkillshareBin
	// Reload repo & target after matrix edit, then run initial outward sync.
	repo, err = model.LoadRepo(repo.Root)
	if err != nil {
		t.Fatal(err)
	}
	tgt, err = repo.Target(tgt.ID)
	if err != nil {
		t.Fatal(err)
	}
	tgt.Home = fakeHome
	tgt.SkillshareBin = origStub
	tgt.InstallHarnesses = false
	tgt.InstallLauncherCLI = false

	tp := PlanTarget(repo, tgt)
	if tp.Error != "" {
		t.Fatalf("PlanTarget error: %s", tp.Error)
	}
	if err := SyncTarget(repo, tp, "init-c1"); err != nil {
		t.Fatalf("SyncTarget failed: %v", err)
	}

	ssDir := filepath.Join(fakeHome, ".local", "share", "agent-config", "skillshare")
	baseSnapshot := filepath.Join(ssDir, ".git", "livery-base-config.yaml")
	if _, err := os.Stat(baseSnapshot); err != nil {
		t.Fatalf("expected SyncTarget to snapshot %s: %v", baseSnapshot, err)
	}

	// 1. Simulate upstream `skillshare push`: add config.yaml to .gitignore, `git rm --cached config.yaml`, commit.
	giPath := filepath.Join(ssDir, ".gitignore")
	giRaw, _ := os.ReadFile(giPath)
	if err := os.WriteFile(giPath, append(giRaw, []byte("config.yaml\n")...), 0o644); err != nil {
		t.Fatal(err)
	}
	runGit(t, ssDir, "rm", "--cached", "-q", "config.yaml")
	runGit(t, ssDir, "add", ".gitignore")
	runGit(t, ssDir, "commit", "-q", "-m", "Update skills from Herdr")

	// checkSkillshareGitPlan should NOT falsely report config.yaml as an un-pulled deletion when intact on disk.
	tpAfterUntrack := PlanTarget(repo, tgt)
	for _, c := range tpAfterUntrack.By("!") {
		if c.Role == "skillshare-git" && strings.Contains(c.Note, "config.yaml") {
			t.Fatalf("unexpected false config.yaml git drift block after skillshare push: %s", c.Note)
		}
	}

	// Advance livery-base to HEAD (just like an outward sync after skillshare push).
	runGit(t, ssDir, "tag", "-f", "livery-base", "HEAD")

	// 2. With `.git/livery-base-config.yaml` present, InspectEnvDrift reports 0 drift items.
	dr := InspectEnvDrift(repo, tgt)
	if !dr.OK || dr.HasDrift || len(dr.Items) != 0 {
		t.Fatalf("expected 0 drift with .git/livery-base-config.yaml present, got ok=%v items=%+v", dr.OK, dr.Items)
	}

	// 3. Even on a legacy host where `.git/livery-base-config.yaml` does not exist yet AND config.yaml is
	//    untracked at `livery-base`, InspectEnvDrift falls back to rendered config and reports 0 false edits.
	if err := os.Remove(baseSnapshot); err != nil {
		t.Fatal(err)
	}
	drLegacy := InspectEnvDrift(repo, tgt)
	if !drLegacy.OK || drLegacy.HasDrift || len(drLegacy.Items) != 0 {
		t.Fatalf("expected 0 false drift on legacy gitignored host, got ok=%v items=%+v", drLegacy.OK, drLegacy.Items)
	}

	// 4. Make one REAL local edit in gitignored config.yaml (add a new MCP server with host-specific home path).
	liveCfgPath := filepath.Join(ssDir, "config.yaml")
	liveRaw, err := os.ReadFile(liveCfgPath)
	if err != nil {
		t.Fatal(err)
	}
	var liveDoc map[string]any
	if err := yaml.Unmarshal(liveRaw, &liveDoc); err != nil {
		t.Fatal(err)
	}
	mcpSec := liveDoc["mcp"].(map[string]any)
	srvs := mcpSec["servers"].(map[string]any)
	srvs["local-added"] = map[string]any{
		"command": filepath.Join(fakeHome, ".local", "bin", "local-added"),
	}
	updatedLive, err := skillshare.EncodeYAML(liveDoc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(liveCfgPath, updatedLive, 0o644); err != nil {
		t.Fatal(err)
	}

	// InspectEnvDrift must detect ONLY the 1 real local edit (NOT demo-mcp, demo-hook, or targets).
	drEdit := InspectEnvDrift(repo, tgt)
	if !drEdit.OK || !drEdit.HasDrift || len(drEdit.Items) != 1 || drEdit.Items[0].ID != "mcp:local-added" {
		t.Fatalf("expected exactly 1 drift item [mcp:local-added], got %+v", drEdit.Items)
	}

	// 5. ApplyBackwardSync imports `local-added` into Catalog, collapses fakeHome -> {home}, snapshots
	//    `.git/livery-base-config.yaml`, and clears drift completely (no infinite apply loop!).
	applyRep := ApplyBackwardSync(repo, tgt, []BackwardDecision{
		{ID: "mcp:local-added", Action: "import_to_catalog"},
	})
	if !applyRep.OK || applyRep.Error != "" {
		t.Fatalf("ApplyBackwardSync failed: %+v", applyRep)
	}
	if _, err := os.Stat(baseSnapshot); err != nil {
		t.Fatalf("expected ApplyBackwardSync to write %s: %v", baseSnapshot, err)
	}

	// Verify Catalog stored `{home}` placeholder instead of host-specific fakeHome.
	afterCatBytes, err := os.ReadFile(catCfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(afterCatBytes), fakeHome) {
		t.Fatalf("catalog/skillshare/config.yaml leaked host home %q:\n%s", fakeHome, string(afterCatBytes))
	}
	if !strings.Contains(string(afterCatBytes), "{home}/.local/bin/local-added") {
		t.Fatalf("expected normalized {home} path for local-added in catalog config:\n%s", string(afterCatBytes))
	}

	// Reload repo and confirm drift is now completely 0.
	repoAfter, err := model.LoadRepo(repo.Root)
	if err != nil {
		t.Fatal(err)
	}
	tgtAfter, err := repoAfter.Target(tgt.ID)
	if err != nil {
		t.Fatal(err)
	}
	tgtAfter.Home = fakeHome
	tgtAfter.SkillshareBin = tgt.SkillshareBin
	drAfter := InspectEnvDrift(repoAfter, tgtAfter)
	if !drAfter.OK || drAfter.HasDrift || len(drAfter.Items) != 0 {
		t.Fatalf("expected 0 drift after ApplyBackwardSync on gitignored config.yaml, got %+v", drAfter.Items)
	}
}
