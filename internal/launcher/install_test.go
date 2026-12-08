package launcher

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestHarnessInstallerPresentAndShimSkip(t *testing.T) {
	if got := NormalizeHarnessName("antigravity"); got != "agy" {
		t.Fatalf("NormalizeHarnessName(antigravity) = %q, want agy", got)
	}
	for _, h := range []string{"agy", "claude", "codex", "opencode", "openclaw"} {
		if !CanInstallHarness(h) {
			t.Fatalf("expected CanInstallHarness(%q) = true", h)
		}
		sc, err := HarnessInstallScript(h, "~/.local/bin", false)
		if err != nil || !strings.Contains(sc, "STATUS=installed") {
			t.Fatalf("HarnessInstallScript(%q) err=%v", h, err)
		}
		cmd := exec.Command("sh", "-n")
		cmd.Stdin = strings.NewReader(sc)
		if out, serr := cmd.CombinedOutput(); serr != nil {
			t.Fatalf("HarnessInstallScript(%q) failed sh -n: %v\n%s", h, serr, out)
		}
		if h == "codex" && (!strings.Contains(sc, "codex-package-") || !strings.Contains(sc, "standalone/current")) {
			t.Fatalf("expected codex installer to use full codex-package standalone bundle")
		}
		if h == "opencode" && (!strings.Contains(sc, "https://opencode.ai/v2/install") || strings.Contains(sc, `https://opencode.ai/install"`)) {
			t.Fatalf("expected opencode installer to use https://opencode.ai/v2/install (not v1-frozen opencode.ai/install)")
		}
	}

	// Verify InstallHarnessLocal detects an already-installed real binary without network calls,
	// while ignoring Livery shims!
	tmp := t.TempDir()
	shimDir := filepath.Join(tmp, "shims")
	realDir := filepath.Join(tmp, "real")
	_ = os.MkdirAll(shimDir, 0o755)
	_ = os.MkdirAll(realDir, 0o755)

	// Write a Livery shim earlier in PATH (must be skipped)
	_ = os.WriteFile(filepath.Join(shimDir, "agy"), []byte("#!/bin/sh\n"+ShimMarker+"\necho shim\n"), 0o755)
	// Write a fake real agy binary in installDir
	_ = os.WriteFile(filepath.Join(realDir, "agy"), []byte("#!/bin/sh\necho '1.5.20-test'\n"), 0o755)

	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	var logBuf bytes.Buffer
	res, err := InstallHarnessLocal("antigravity", realDir, &logBuf, false)
	if err != nil {
		t.Fatalf("InstallHarnessLocal: %v (log=%s)", err, logBuf.String())
	}
	if !res.OK || res.Status != "present" || res.Harness != "agy" || res.Version != "1.5.20-test" {
		t.Fatalf("unexpected result: %+v", res)
	}

	_, nfErr := ResolveBinary("definitely-missing-harness-xyz", map[string]string{"PATH": shimDir})
	if !IsBinaryNotFound(nfErr) {
		t.Fatalf("expected IsBinaryNotFound=true for %v", nfErr)
	}
}
