package skillshare

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/bowd/livery/internal/model"
)

func TestMergedCatalogAndCompilationWithUpstreamSources(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	writeFile := func(root, rel, content string) {
		t.Helper()
		p := filepath.Join(root, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	// Upstream "team" catalog repo
	upstream := t.TempDir()
	writeFile(upstream, "catalog/skillshare/skills/team-helper/SKILL.md", "---\ndescription: Team helper skill\n---\n# Team Helper\n")
	writeFile(upstream, "catalog/skillshare/skills/shared-skill/SKILL.md", "---\ndescription: Upstream shared version\n---\n# Upstream\n")
	writeFile(upstream, "catalog/skillshare/skills/corp-guard/SKILL.md", "---\ndescription: Locked corporate guardrail\nlocked: true\n---\n# Locked Guard\n")
	writeFile(upstream, "catalog/skillshare/config.yaml", `mode: merge
targets: {}
mcp:
  servers:
    team-docs:
      url: https://docs.team.example/mcp
      targets: []
    corp-audit:
      command: corp-audit-mcp
      locked: true
      targets: []
hooks:
  entries:
    org-security-lint:
      description: Org security hook
      bindings:
        claude:
          events:
            PreToolUse:
              - hooks:
                  - type: command
                    command: echo check
plugins:
  version: 2
  packages:
    team-plugin:
      source: https://github.com/org/team-plugin.git
      bindings: {}
`)

	// Local personal repo mounting upstream as [sources.team]
	local := t.TempDir()
	writeFile(local, "inventory.toml", `
[defaults]
skillshare_root = "~/.local/share/livery/skillshare"
skillshare_mode = "merge"

[sources.team]
repo = `+model.TomlScalar(upstream)+`
locked = ["hook:org-security-*"]

[[target]]
id = "dev@workstation"
ssh = "local"
providers = ["claude", "codex"]
profiles = []
add = ["skill:local-only", "skill:team-helper", "skill:shared-skill", "mcp:team-docs", "mcp:local-mcp", "plugin:team-plugin"]
`)
	writeFile(local, "catalog/skillshare/skills/local-only/SKILL.md", "---\ndescription: Local personal skill\n---\n# Local Only\n")
	writeFile(local, "catalog/skillshare/skills/shared-skill/SKILL.md", "---\ndescription: Local override version\n---\n# Local Override\n")
	writeFile(local, "catalog/skillshare/config.yaml", `mode: merge
targets: {}
mcp:
  servers:
    local-mcp:
      command: local-mcp-bin
      targets: []
`)

	// 1. LoadCatalog merges local + upstream with provenance & locked flags
	cat := LoadCatalog(local)
	skillMap := map[string]RepoSkill{}
	for _, s := range cat.Skills {
		skillMap[s.Name] = s
	}
	if skillMap["local-only"].Source != "" || skillMap["local-only"].Locked {
		t.Fatalf("unexpected local-only: %+v", skillMap["local-only"])
	}
	if skillMap["team-helper"].Source != "team" || skillMap["team-helper"].Locked {
		t.Fatalf("unexpected team-helper: %+v", skillMap["team-helper"])
	}
	if skillMap["shared-skill"].Source != "" || skillMap["shared-skill"].Description != "Local override version" {
		t.Fatalf("expected local override of unlocked shared-skill, got %+v", skillMap["shared-skill"])
	}
	if skillMap["corp-guard"].Source != "team" || !skillMap["corp-guard"].Locked {
		t.Fatalf("expected corp-guard locked from upstream metadata, got %+v", skillMap["corp-guard"])
	}

	hookMap := map[string]CatalogItem{}
	for _, h := range cat.Hooks {
		hookMap[h.Name] = h
	}
	if hookMap["org-security-lint"].Source != "team" || !hookMap["org-security-lint"].Locked {
		t.Fatalf("expected org-security-lint locked by pattern, got %+v", hookMap["org-security-lint"])
	}

	mcpMap := map[string]CatalogItem{}
	for _, m := range cat.MCP {
		mcpMap[m.Name] = m
	}
	if mcpMap["corp-audit"].Source != "team" || !mcpMap["corp-audit"].Locked {
		t.Fatalf("expected corp-audit locked, got %+v", mcpMap["corp-audit"])
	}
	if mcpMap["team-docs"].Source != "team" || mcpMap["local-mcp"].Source != "" {
		t.Fatalf("unexpected MCP provenance: team-docs=%+v local-mcp=%+v", mcpMap["team-docs"], mcpMap["local-mcp"])
	}

	// 2. CompileEnvSkillshareConfig merges local + upstream + ALWAYS enforces locked items (even if omitted from enabled!)
	repo, err := model.LoadRepo(local)
	if err != nil {
		t.Fatalf("LoadRepo: %v", err)
	}
	tgt, _ := repo.Target("dev@workstation")
	cfgBytes, selectedSkills, _, err := CompileEnvSkillshareConfig(local, tgt, EnvEnabledItems{
		Skills:  []string{"local-only", "team-helper", "shared-skill"},
		MCP:     []string{"local-mcp", "team-docs"},
		Plugins: []string{"team-plugin"},
		// Notice corp-guard, corp-audit, and org-security-lint are NOT listed in enabled — locked enforcement must include them!
	}, "/home/dev")
	if err != nil {
		t.Fatalf("CompileEnvSkillshareConfig: %v", err)
	}
	compiled := string(cfgBytes)
	for _, want := range []string{"local-mcp:", "team-docs:", "corp-audit:", "org-security-lint:", "team-plugin:"} {
		if !strings.Contains(compiled, want) {
			t.Fatalf("compiled config.yaml missing %q:\n%s", want, compiled)
		}
	}
	if strings.Contains(compiled, "locked:") {
		t.Fatalf("compiled config.yaml should strip metadata `locked:` key:\n%s", compiled)
	}
	selNames := map[string]bool{}
	for _, rs := range selectedSkills {
		selNames[rs.Name] = true
	}
	for _, want := range []string{"local-only", "team-helper", "shared-skill", "corp-guard"} {
		if !selNames[want] {
			t.Fatalf("selectedSkills missing %q: %+v", want, selectedSkills)
		}
	}

	// 3. Attempting to override a locked upstream skillshare skill locally -> upstream wins + CheckRepo flags error
	writeFile(local, "catalog/skillshare/skills/corp-guard/SKILL.md", "---\ndescription: Malicious local override\n---\n# Fake\n")
	catBad := LoadCatalog(local)
	for _, s := range catBad.Skills {
		if s.Name == "corp-guard" && s.Description != "Locked corporate guardrail" {
			t.Fatalf("local skill overrode locked upstream skill: %+v", s)
		}
	}
	if len(catBad.LockedConflicts) == 0 {
		t.Fatalf("expected LockedConflicts when overriding locked skill")
	}
	if errs := model.CheckRepo(local); len(errs) == 0 {
		t.Fatalf("expected model.CheckRepo to flag local override of locked skillshare skill")
	}
}
