package model

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAgentSpecRoundTripAndCheckValidation(t *testing.T) {
	root := t.TempDir()
	inv := `
[[target]]
id = "dev@local"
ssh = "local"
providers = ["claude", "codex"]
profiles = ["base"]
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
	if err := os.MkdirAll(filepath.Join(root, "launchers"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "launchers", "claude-gateway.toml"), []byte("id = \"claude-gateway\"\nharness = \"claude\"\nprofile = \"gateway\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Valid agent spec passes CheckRepo
	spec := &AgentSpec{
		Name:        "tally",
		Description: "Project tracker",
		Target:      "dev@local",
		Harness:     "claude",
		Profile:     "gateway",
		CWD:         "~/workspace/app",
		Roles:       []string{"pm", "tally"},
		Args:        []string{"--dangerously-skip-permissions"},
		Meta:        map[string]any{"hyphae.handle": "tally"},
	}
	if _, err := WriteAgentSpec(root, spec); err != nil {
		t.Fatalf("WriteAgentSpec: %v", err)
	}
	if errs := CheckRepo(root); len(errs) != 0 {
		t.Fatalf("expected valid repo with agent spec, got errors: %v", errs)
	}
	repo, err := LoadRepo(root)
	if err != nil {
		t.Fatalf("LoadRepo: %v", err)
	}
	loaded := repo.Agents["tally"]
	if loaded == nil || loaded.Harness != "claude" || loaded.Profile != "gateway" || len(loaded.Roles) != 2 || loaded.Meta["hyphae.handle"] != "tally" {
		t.Fatalf("unexpected loaded agent: %+v", loaded)
	}

	// 2. Reserved name collision is rejected by ValidateAgentName & CheckRepo
	if err := ValidateAgentName("claude"); err == nil {
		t.Fatalf("expected ValidateAgentName(claude) to fail")
	}
	if err := ValidateAgentName("sync"); err == nil {
		t.Fatalf("expected ValidateAgentName(sync) to fail")
	}
	badTOML := `
name = "sync"
harness = "claude"
profile = "missing-prof"
target = "ghost@nowhere"
[meta]
roles = "tampered"
api_key = "sk-ant-api03-123456789012345678901234567890"
`
	if err := os.WriteFile(filepath.Join(root, "agents", "sync.toml"), []byte(badTOML), 0o644); err != nil {
		t.Fatal(err)
	}
	errs := strings.Join(CheckRepo(root), "\n")
	for _, want := range []string{"reserved", "unknown claude profile", "unknown target", "reserved operator key", "literal secret"} {
		if !strings.Contains(errs, want) {
			t.Errorf("expected CheckRepo error containing %q, got:\n%s", want, errs)
		}
	}
}
