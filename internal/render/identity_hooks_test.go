package render

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bowd/livery/internal/model"
	"github.com/bowd/livery/internal/skillshare"
)

func TestRenderAgentsAndFleetIdentityHooks(t *testing.T) {
	root := t.TempDir()
	inv := `
[[target]]
id = "dev@local"
ssh = "local"
providers = ["claude", "codex"]
profiles = ["base"]
skillshare_targets = ["claude", "codex", "antigravity-cli", "opencode"]
skillshare_manage_hooks = true
`
	if err := os.WriteFile(filepath.Join(root, "inventory.toml"), []byte(inv), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "profiles"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "profiles", "base.toml"), []byte("description = \"base\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := model.WriteAgentSpec(root, &model.AgentSpec{
		Name:    "planner",
		Harness: "claude",
		Roles:   []string{"pm"},
	}); err != nil {
		t.Fatal(err)
	}

	repo, err := model.LoadRepo(root)
	if err != nil {
		t.Fatalf("LoadRepo: %v", err)
	}

	// 1. Livery identity hooks are a runtime integration (NOT a Catalog/Matrix hook item)
	cat := skillshare.LoadCatalogForRepo(repo)
	for _, h := range cat.Hooks {
		if h.Name == skillshare.BuiltinIdentityHookName {
			t.Fatalf("expected %q omitted from Catalog hooks, got %+v", skillshare.BuiltinIdentityHookName, cat.Hooks)
		}
	}

	// 2. sync_identity_hooks defaults to true -> wires all 4 harnesses + agents/*.toml
	tgt := repo.Targets[0]
	if !tgt.SyncIdentityHooks {
		t.Fatalf("expected SyncIdentityHooks default true")
	}
	rend, err := RenderTarget(repo, tgt)
	if err != nil {
		t.Fatalf("RenderTarget: %v", err)
	}
	FinalizeSkillshareConfig(repo, tgt, rend.Items, "/home/dev")
	FinalizeIdentityHooks(rend.Items, "/home/dev")

	byPath := map[string]*Item{}
	for _, it := range rend.Items {
		byPath[it.Path] = it
	}

	// Declarative agents/<name>.toml synced to ~/.local/share/livery/agents/
	agItem := byPath["~/.local/share/livery/agents/planner.toml"]
	if agItem == nil || !strings.Contains(string(agItem.Content), `name = "planner"`) {
		t.Fatalf("missing synced agent spec item: %+v", agItem)
	}

	// Skillshare config.yaml includes livery-identity hook for Claude & Codex with resolved home
	ssItem := byPath["~/.local/share/livery/skillshare/config.yaml"]
	if ssItem == nil {
		t.Fatalf("missing skillshare config.yaml")
	}
	ssText := string(ssItem.Content)
	for _, want := range []string{
		"livery-identity:",
		"/home/dev/.local/bin/liv hook claude session-start",
		"/home/dev/.local/bin/liv hook claude user-prompt-submit",
		"/home/dev/.local/bin/liv hook codex session-start",
		"/home/dev/.local/bin/liv hook codex user-prompt-submit",
	} {
		if !strings.Contains(ssText, want) {
			t.Errorf("skillshare config missing %q:\n%s", want, ssText)
		}
	}

	// Antigravity plugin & hooks.json rendered with resolved home
	agyPlugin := byPath["~/.gemini/config/plugins/livery/plugin.json"]
	agyHooks := byPath["~/.gemini/config/plugins/livery/hooks.json"]
	if agyPlugin == nil || agyHooks == nil || !strings.Contains(string(agyHooks.Content), "/home/dev/.local/bin/liv hook agy pre-invocation") {
		t.Fatalf("unexpected AGY hook items: plugin=%v hooks=%v", agyPlugin != nil, agyHooks)
	}

	// OpenCode plugin rendered with resolved home
	ocPlugin := byPath["~/.config/opencode/plugins/livery.ts"]
	if ocPlugin == nil || !strings.Contains(string(ocPlugin.Content), `"/home/dev/.local/bin/liv"`) {
		t.Fatalf("unexpected OpenCode plugin item: %+v", ocPlugin)
	}

	// 3. Toggling sync_identity_hooks = false cleanly disables all 4 harnesses
	tgt.SyncIdentityHooks = false
	rendOff, err := RenderTarget(repo, tgt)
	if err != nil {
		t.Fatalf("RenderTarget disabled: %v", err)
	}
	for _, it := range rendOff.Items {
		if it.Role == "identity-hook" {
			t.Fatalf("expected identity hooks disabled, found %s", it.Path)
		}
		if it.Role == "skillshare-config" && strings.Contains(string(it.Content), "livery-identity") {
			t.Fatalf("expected livery-identity omitted from skillshare config when sync_identity_hooks=false")
		}
	}
}
