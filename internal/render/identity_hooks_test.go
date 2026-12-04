package render

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bowd/livery/internal/model"
)

func TestRenderAgentsAndFleetIdentityHooks(t *testing.T) {
	root := t.TempDir()
	inv := `
[[target]]
id = "dev@local"
ssh = "local"
providers = ["claude", "codex"]
profiles = ["base"]
skillshare_targets = ["claude", "codex", "agy", "opencode"]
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
	tgt := repo.Targets[0]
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

	// 1. Declarative agents/<name>.toml synced to ~/.local/share/livery/agents/
	agItem := byPath["~/.local/share/livery/agents/planner.toml"]
	if agItem == nil || !strings.Contains(string(agItem.Content), `name = "planner"`) {
		t.Fatalf("missing synced agent spec item: %+v", agItem)
	}

	// 2. Skillshare config.yaml includes built-in livery-identity hook for Claude & Codex with resolved home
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

	// 3. Antigravity plugin & hooks.json rendered with resolved home
	agyPlugin := byPath["~/.gemini/config/plugins/livery/plugin.json"]
	agyHooks := byPath["~/.gemini/config/plugins/livery/hooks.json"]
	if agyPlugin == nil || agyHooks == nil || !strings.Contains(string(agyHooks.Content), "/home/dev/.local/bin/liv hook agy pre-invocation") {
		t.Fatalf("unexpected AGY hook items: plugin=%v hooks=%v", agyPlugin != nil, agyHooks)
	}

	// 4. OpenCode plugin rendered with resolved home
	ocPlugin := byPath["~/.config/opencode/plugins/livery.ts"]
	if ocPlugin == nil || !strings.Contains(string(ocPlugin.Content), `"/home/dev/.local/bin/liv"`) {
		t.Fatalf("unexpected OpenCode plugin item: %+v", ocPlugin)
	}

	// 5. Removing hook:livery-identity cleanly opts out of all fleet identity hooks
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
