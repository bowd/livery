package fleet

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/bowd/livery/internal/model"
)

func TestTargetHarnessesIncludesEnvOverridesAndAgents(t *testing.T) {
	root := t.TempDir()
	inv := `
[[target]]
id = "dev@linux"
ssh = "dev@linux"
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
	if err := os.MkdirAll(filepath.Join(root, "env-overrides"), 0o755); err != nil {
		t.Fatal(err)
	}
	ov := "mode: merge\ntargets:\n  antigravity-cli: {}\n  claude: {}\n  codex: {}\n  opencode: {}\n  pi: {}\n"
	if err := os.WriteFile(filepath.Join(root, "env-overrides", "dev@linux.yaml"), []byte(ov), 0o644); err != nil {
		t.Fatal(err)
	}
	repo, err := model.LoadRepo(root)
	if err != nil {
		t.Fatalf("LoadRepo: %v", err)
	}
	got := TargetHarnesses(repo, repo.Targets[0])
	want := []string{"agy", "claude", "codex", "opencode"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("TargetHarnesses = %v, want %v", got, want)
	}
}

func TestExtractAndCompareSemver(t *testing.T) {
	cases := []struct {
		raw  string
		want string
	}{
		{"2.1.332 (Claude Code)", "2.1.332"},
		{"codex-cli 0.172.0", "0.172.0"},
		{"rust-v0.172.0", "0.172.0"},
		{"1.5.20", "1.5.20"},
		{"skillshare v0.33.0", "0.33.0"},
		{"omp/15.1.5", "15.1.5"},
		{"OpenClaw 2026.11.10 (6ea542f)", "2026.11.10"},
		{"2026.12.04-3564be9", "2026.12.04-3564be9"},
		{"grok 1.0.5 (5115b46bc9) [stable]", "1.0.5"},
		{"crush version v0.3.0", "0.3.0"},
	}
	for _, tc := range cases {
		if got := ExtractSemver(tc.raw); got != tc.want {
			t.Fatalf("ExtractSemver(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}

	if CompareSemver("2.1.330", "2.1.332") >= 0 {
		t.Fatal("expected 2.1.330 < 2.1.332")
	}
	if CompareSemver("0.171.0", "0.172.0") >= 0 {
		t.Fatal("expected 0.171.0 < 0.172.0")
	}
	if CompareSemver("2.10.0", "2.9.9") <= 0 {
		t.Fatal("expected 2.10.0 > 2.9.9")
	}
	if CompareSemver("2026.09.10-fd3934a", "2026.12.04-3564be9") >= 0 {
		t.Fatal("expected 2026.09.10-fd3934a < 2026.12.04-3564be9")
	}
	if CompareSemver("2026.4.29", "2026.12.4") >= 0 {
		t.Fatal("expected 2026.4.29 < 2026.12.4")
	}
	if CompareSemver("1.5.20", "1.5.20") != 0 {
		t.Fatal("expected 1.5.20 == 1.5.20")
	}
}

func TestDiscoverableHarnessesRegistry(t *testing.T) {
	seen := map[string]bool{}
	for _, e := range DiscoverableHarnesses {
		if e.Name == "" || len(e.Binaries) == 0 {
			t.Fatalf("invalid catalog entry: %+v", e)
		}
		if seen[e.Name] {
			t.Fatalf("duplicate harness entry %q", e.Name)
		}
		seen[e.Name] = true
		if e.Name == "cursor" {
			for _, b := range e.Binaries {
				if b == "cursor" {
					t.Fatalf("cursor entry must probe cursor-agent, not the Electron IDE binary")
				}
			}
		}
	}
	for _, want := range []string{"agy", "claude", "codex", "opencode", "omp", "pi", "cursor", "gemini", "amp", "openclaw"} {
		if !seen[want] {
			t.Fatalf("missing expected harness %q in DiscoverableHarnesses", want)
		}
	}
	if discoverableByName["openclaw"].AutoDiscover {
		t.Fatal("openclaw should not be auto-discovered unless explicitly configured")
	}
}
