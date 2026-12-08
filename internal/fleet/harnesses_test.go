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

func TestDetectInstallMethodAndUpgradeScripts(t *testing.T) {
	home := "/home/dev"
	cases := []struct {
		name      string
		harness   string
		bin       string
		real      string
		wantMeth  string
		wantMeta  string
		wantUpd   bool
	}{
		{
			name:     "local dev sandbox symlink stays read-only",
			harness:  "openclaw",
			bin:      "/home/dev/.local/bin/openclaw",
			real:     "/home/dev/Workspace/sandbox/node_modules/openclaw/openclaw.mjs",
			wantMeth: "local-dev",
			wantUpd:  false,
		},
		{
			name:     "mise node shim resolves mise-npm before nix store",
			harness:  "openclaw",
			bin:      "/home/dev/.local/share/mise/shims/openclaw",
			real:     "/home/dev/.local/share/mise/installs/node/22.19.0/bin/openclaw",
			wantMeth: "mise-npm",
			wantMeta: "/home/dev/.local/share/mise/installs/node/22.19.0/bin",
			wantUpd:  true,
		},
		{
			name:     "mise shim fallback when real points to nix mise binary",
			harness:  "openclaw",
			bin:      "/home/dev/.local/share/mise/shims/openclaw",
			real:     "/nix/store/abc123-mise/bin/mise",
			wantMeth: "mise-npm",
			wantUpd:  true,
		},
		{
			name:     "nix store package stays read-only",
			harness:  "claude",
			bin:      "/run/current-system/sw/bin/claude",
			real:     "/nix/store/xyz-claude-code/bin/claude",
			wantMeth: "nix",
			wantUpd:  false,
		},
		{
			name:     "homebrew cellar uses brew formula",
			harness:  "gemini",
			bin:      "/opt/homebrew/bin/gemini",
			real:     "/opt/homebrew/Cellar/gemini-cli/0.72.0/bin/gemini",
			wantMeth: "brew",
			wantMeta: "gemini-cli",
			wantUpd:  true,
		},
		{
			name:     "bun global install",
			harness:  "pi",
			bin:      "/home/dev/.bun/bin/pi",
			real:     "/home/dev/.bun/install/global/node_modules/@mariozechner/pi-coding-agent/cli.js",
			wantMeth: "bun",
			wantUpd:  true,
		},
		{
			name:     "npm prefix global install",
			harness:  "gemini",
			bin:      "/home/dev/.npm-global/bin/gemini",
			real:     "/home/dev/.npm-global/lib/node_modules/@google/gemini-cli/dist/index.js",
			wantMeth: "npm",
			wantMeta: "/home/dev/.npm-global",
			wantUpd:  true,
		},
		{
			name:     "standalone omp uses self updater",
			harness:  "omp",
			bin:      "/home/dev/.local/bin/omp",
			real:     "/home/dev/.local/bin/omp",
			wantMeth: "self",
			wantUpd:  true,
		},
		{
			name:     "versioned cursor-agent uses self updater",
			harness:  "cursor",
			bin:      "/home/dev/.local/bin/cursor-agent",
			real:     "/home/dev/.local/share/cursor-agent/versions/2026.12.04-3564be9/cursor-agent",
			wantMeth: "self",
			wantUpd:  true,
		},
		{
			name:     "opencode uses official installer",
			harness:  "opencode",
			bin:      "/home/dev/.local/bin/opencode",
			real:     "/home/dev/.opencode/bin/opencode",
			wantMeth: "installer",
			wantUpd:  true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := detectInstallMethod(tc.harness, tc.bin, tc.real, home)
			if got.Method != tc.wantMeth || got.Meta != tc.wantMeta || got.CanUpdate != tc.wantUpd {
				t.Fatalf("detectInstallMethod(%s) = %+v, want method=%q meta=%q canUpdate=%v",
					tc.harness, got, tc.wantMeth, tc.wantMeta, tc.wantUpd)
			}
			if got.CanUpdate && got.Method != "installer" {
				sc, err := buildInPlaceUpgradeScript(HarnessVersionStatus{
					Harness:       tc.harness,
					Binary:        tc.bin,
					InstallMethod: got.Method,
					installMeta:   got.Meta,
				}, false)
				if err != nil || sc == "" {
					t.Fatalf("buildInPlaceUpgradeScript(%s/%s) failed: %v", tc.harness, got.Method, err)
				}
			}
		})
	}
}
