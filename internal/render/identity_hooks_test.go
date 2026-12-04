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

	// 1. Built-in livery-identity hook is always surfaced in the Catalog even before config.yaml exists
	cat := skillshare.LoadCatalogForRepo(repo)
	foundBuiltin := false
	for _, h := range cat.Hooks {
		if h.Name == skillshare.BuiltinIdentityHookName && h.Source == "builtin" {
			foundBuiltin = true
		}
	}
	if !foundBuiltin {
		t.Fatalf("expected built-in %q in LoadCatalogForRepo().Hooks, got %+v", skillshare.BuiltinIdentityHookName, cat.Hooks)
	}

	// 2. Without hook:livery-identity assigned on the target, nothing is silently injected
	tgt := repo.Targets[0]
	rendUnassigned, err := RenderTarget(repo, tgt)
	if err != nil {
		t.Fatalf("RenderTarget unassigned: %v", err)
	}
	for _, it := range rendUnassigned.Items {
		if it.Role == "identity-hook" {
			t.Fatalf("expected no identity hooks when unassigned, found %s", it.Path)
		}
		if it.Role == "skillshare-config" && strings.Contains(string(it.Content), "livery-identity") {
			t.Fatalf("expected no silent livery-identity injection in skillshare config when unassigned:\n%s", it.Content)
		}
	}

	// 3. Enabling hook:livery-identity (via Matrix/target.Add) wires all 4 harnesses + agents/*.toml
	tgt.Add = []string{"hook:livery-identity"}
	rend, err := RenderTarget(repo, tgt)
	if err != nil {
		t.Fatalf("RenderTarget enabled: %v", err)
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

	// 4. Materializing into catalog/skillshare/config.yaml turns it into a real editable catalog hook
	if _, err := skillshare.EnsureCatalogIdentityHook(root); err != nil {
		t.Fatalf("EnsureCatalogIdentityHook: %v", err)
	}
	catAfter := skillshare.LoadCatalogForRepo(repo)
	foundLocal := false
	for _, h := range catAfter.Hooks {
		if h.Name == skillshare.BuiltinIdentityHookName && h.Source == "" {
			foundLocal = true
		}
	}
	if !foundLocal {
		t.Fatalf("expected materialized local %q in catalog, got %+v", skillshare.BuiltinIdentityHookName, catAfter.Hooks)
	}
	rendMat, err := RenderTarget(repo, tgt)
	if err != nil {
		t.Fatalf("RenderTarget materialized: %v", err)
	}
	FinalizeSkillshareConfig(repo, tgt, rendMat.Items, "/home/dev")
	for _, it := range rendMat.Items {
		if it.Role == "skillshare-config" {
			if !strings.Contains(string(it.Content), "/home/dev/.local/bin/liv hook claude session-start") {
				t.Fatalf("expected materialized catalog hook compiled with resolved home:\n%s", it.Content)
			}
		}
	}

	// 5. Removing hook:livery-identity cleanly disables all 4 harnesses
	tgt.Remove = []string{"hook:livery-identity"}
	rendOptOut, err := RenderTarget(repo, tgt)
	if err != nil {
		t.Fatalf("RenderTarget opt-out: %v", err)
	}
	for _, it := range rendOptOut.Items {
		if it.Role == "identity-hook" {
			t.Fatalf("expected identity hooks opted out, found %s", it.Path)
		}
		if it.Role == "skillshare-config" && strings.Contains(string(it.Content), "livery-identity") {
			t.Fatalf("expected livery-identity omitted from skillshare config on opt-out")
		}
	}
}
