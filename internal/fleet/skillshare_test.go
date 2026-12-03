package fleet

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/bowd/livery/internal/model"
)

func TestParseHerdrModVersionJS(t *testing.T) {
	raw := `// The skillshare release this panel shipped with.
export const VERSION = "0.35.0"; // x-release-please-version
`
	if got := parseHerdrModVersionJS(raw); got != "0.35.0" {
		t.Fatalf("parseHerdrModVersionJS = %q, want 0.35.0", got)
	}
	if got := parseHerdrModVersionJS("export const VERSION = 'v0.34.2';"); got != "0.34.2" {
		t.Fatalf("parseHerdrModVersionJS(single quotes) = %q, want 0.34.2", got)
	}
	if got := parseHerdrModVersionJS("no version here"); got != "" {
		t.Fatalf("expected empty version, got %q", got)
	}
}

func TestCheckFleetSkillshareStatuses(t *testing.T) {
	// Target 1: up_to_date stub in fakeHome/.local/bin/skillshare
	home1 := t.TempDir()
	binDir1 := filepath.Join(home1, ".local", "bin")
	if err := os.MkdirAll(binDir1, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir1, "skillshare"), []byte("#!/bin/sh\necho 'skillshare v0.35.0'\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Target 2: outdated stub
	home2 := t.TempDir()
	binDir2 := filepath.Join(home2, ".local", "bin")
	if err := os.MkdirAll(binDir2, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(binDir2, "skillshare"), []byte("#!/bin/sh\necho 'skillshare v0.34.2'\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	targets := []*model.Target{
		{ID: "dev@up-to-date", SSH: "local", Home: home1, SkillshareBin: filepath.Join(binDir1, "skillshare")},
		{ID: "dev@outdated", SSH: "local", Home: home2, SkillshareBin: filepath.Join(binDir2, "skillshare")},
	}
	rep := checkFleetSkillshareWithLatest(targets, "0.35.0", false)
	if rep.ReachableTargets != 2 || rep.TotalOutdated != 1 || rep.TotalMissing != 0 || rep.ActionNeeded != 1 {
		t.Fatalf("unexpected report summary: %+v", rep)
	}
	if rep.Targets[0].Status != "up_to_date" || rep.Targets[0].Installed != "0.35.0" {
		t.Fatalf("unexpected target[0]: %+v", rep.Targets[0])
	}
	if rep.Targets[1].Status != "outdated" || rep.Targets[1].Installed != "0.34.2" {
		t.Fatalf("unexpected target[1]: %+v", rep.Targets[1])
	}

	// Verify local Herdr mod status detection via HERDR_APP_HOME
	herdrHome := t.TempDir()
	modDir := filepath.Join(herdrHome, "mods", "skillshare")
	if err := os.MkdirAll(modDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modDir, "version.js"), []byte(`export const VERSION = "0.34.2";`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HERDR_APP_HOME", herdrHome)
	modSt := CheckLocalSkillshareHerdrMod("0.35.0")
	if !modSt.Installed || modSt.Status != "outdated" || modSt.Version != "0.34.2" {
		t.Fatalf("unexpected Herdr mod status: %+v", modSt)
	}
}
