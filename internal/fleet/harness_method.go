package fleet

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/bowd/livery/internal/launcher"
	"github.com/bowd/livery/internal/model"
	"github.com/bowd/livery/internal/remote"
)

// IsKnownHarness returns true if name matches either an auto-installable harness or an entry
// in DiscoverableHarnesses (for example `omp`, `cursor`, `pi`, `gemini`, `amp`).
func IsKnownHarness(name string) bool {
	h := launcher.NormalizeHarnessName(name)
	if launcher.CanInstallHarness(h) {
		return true
	}
	_, ok := discoverableByName[h]
	return ok
}

type detectedInstall struct {
	Method    string // "installer" | "self" | "brew" | "mise-npm" | "bun" | "pnpm" | "npm" | "uv" | "nix" | "local-dev" | "unknown"
	Meta      string // formula / npm prefix / mise node bin dir / uv tool name
	CanUpdate bool
}

var devCheckoutFolders = []string{
	"/Workspace/",
	"/workspace/",
	"/src/",
	"/dev/",
	"/projects/",
	"/code/",
	"/repos/",
}

// detectInstallMethod classifies how an already-installed harness binary was installed
// using its discovered PATH location and resolved real path (following symlinks and mise shims).
func detectInstallMethod(harness, binPath, realPath, home string) detectedInstall {
	h := launcher.NormalizeHarnessName(harness)
	entry := discoverableByName[h]
	real := strings.TrimSpace(realPath)
	if real == "" {
		real = binPath
	}

	// 1. Protect local dev checkouts / sandboxes (never overwrite symlinks into user workspaces)
	if home != "" {
		cleanHome := strings.TrimRight(home, "/")
		for _, sub := range devCheckoutFolders {
			if strings.HasPrefix(real, cleanHome+sub) {
				return detectedInstall{Method: "local-dev", CanUpdate: false}
			}
		}
	}

	// 2. Mise-managed Node tools (check BEFORE /nix/store because mise itself may be in /nix/store on NixOS)
	isMiseShim := strings.Contains(binPath, "/mise/shims/")
	if idx := strings.Index(real, "/mise/installs/node/"); idx >= 0 {
		if entry.NPM != "" {
			rest := real[idx+len("/mise/installs/node/"):]
			if slash := strings.IndexByte(rest, '/'); slash > 0 {
				nodeBinDir := real[:idx+len("/mise/installs/node/")+slash] + "/bin"
				return detectedInstall{Method: "mise-npm", Meta: nodeBinDir, CanUpdate: true}
			}
		}
		return detectedInstall{Method: "mise", CanUpdate: false}
	}
	if isMiseShim {
		if entry.NPM != "" {
			return detectedInstall{Method: "mise-npm", CanUpdate: true}
		}
		return detectedInstall{Method: "mise", CanUpdate: false}
	}

	// 3. Nix store (managed declaratively by NixOS / Home Manager — read-only)
	if strings.HasPrefix(real, "/nix/store/") {
		return detectedInstall{Method: "nix", CanUpdate: false}
	}

	// 4. Homebrew Cellar (macOS / Linuxbrew)
	if idx := strings.Index(real, "/Cellar/"); idx >= 0 {
		rest := real[idx+len("/Cellar/"):]
		if slash := strings.IndexByte(rest, '/'); slash > 0 {
			formula := rest[:slash]
			if formula != "" {
				return detectedInstall{Method: "brew", Meta: formula, CanUpdate: true}
			}
		}
	}

	// 5. Bun global installs
	if strings.Contains(real, "/.bun/") || strings.Contains(binPath, "/.bun/bin/") {
		return detectedInstall{Method: "bun", CanUpdate: entry.NPM != ""}
	}

	// 6. pnpm global installs
	if strings.Contains(real, "/pnpm/") || strings.Contains(binPath, "/pnpm/") {
		return detectedInstall{Method: "pnpm", CanUpdate: entry.NPM != ""}
	}

	// 7. npm prefix global installs (<prefix>/lib/node_modules/<pkg>/...)
	if idx := strings.Index(real, "/lib/node_modules/"); idx > 0 {
		prefix := real[:idx]
		return detectedInstall{Method: "npm", Meta: prefix, CanUpdate: entry.NPM != ""}
	}

	// 8. uv tool installs (~/.local/share/uv/tools/<pkg>/...)
	if idx := strings.Index(real, "/uv/tools/"); idx >= 0 {
		rest := real[idx+len("/uv/tools/"):]
		if slash := strings.IndexByte(rest, '/'); slash > 0 {
			tool := rest[:slash]
			if tool != "" {
				return detectedInstall{Method: "uv", Meta: tool, CanUpdate: true}
			}
		}
	}

	// 9. Standalone binaries with built-in self-updaters
	switch h {
	case "omp", "cursor", "amp":
		return detectedInstall{Method: "self", CanUpdate: true}
	}

	// 10. Official Livery installers (`agy`, `claude`, `codex`, `opencode`)
	if launcher.CanInstallHarness(h) {
		return detectedInstall{Method: "installer", CanUpdate: true}
	}

	return detectedInstall{Method: "unknown", CanUpdate: false}
}

func shQuoteHarness(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func buildInPlaceUpgradeScript(hs HarnessVersionStatus, force bool) (string, error) {
	h := launcher.NormalizeHarnessName(hs.Harness)
	entry := discoverableByName[h]
	bin := hs.Binary
	if bin == "" {
		bin = candidateBinariesForHarness(h)[0]
	}

	var updateCmd string
	switch hs.InstallMethod {
	case "self":
		switch h {
		case "omp":
			if force {
				updateCmd = shQuoteHarness(bin) + " update --force >&2"
			} else {
				updateCmd = shQuoteHarness(bin) + " update >&2"
			}
		case "cursor":
			updateCmd = shQuoteHarness(bin) + " update >&2"
		case "amp":
			updateCmd = shQuoteHarness(bin) + " update >&2"
		default:
			return "", fmt.Errorf("no self-updater command configured for %s", h)
		}
	case "brew":
		if hs.installMeta == "" {
			return "", fmt.Errorf("missing Homebrew formula for %s", h)
		}
		updateCmd = "brew upgrade " + shQuoteHarness(hs.installMeta) + " >&2"
	case "mise-npm":
		if entry.NPM == "" {
			return "", fmt.Errorf("no npm package configured for %s", h)
		}
		pkg := shQuoteHarness(entry.NPM + "@latest")
		if hs.installMeta != "" {
			npmBin := shQuoteHarness(filepath.Join(hs.installMeta, "npm"))
			updateCmd = fmt.Sprintf(`export PATH=%s:"$PATH"; %s install -g %s >&2; command -v mise >/dev/null 2>&1 && mise reshim >/dev/null 2>&1 || true`,
				shQuoteHarness(hs.installMeta), npmBin, pkg)
		} else {
			updateCmd = fmt.Sprintf(`mise exec -- npm install -g %s >&2; mise reshim >/dev/null 2>&1 || true`, pkg)
		}
	case "bun":
		if entry.NPM == "" {
			return "", fmt.Errorf("no npm package configured for %s", h)
		}
		updateCmd = "bun add -g " + shQuoteHarness(entry.NPM+"@latest") + " >&2"
	case "pnpm":
		if entry.NPM == "" {
			return "", fmt.Errorf("no npm package configured for %s", h)
		}
		updateCmd = "pnpm add -g " + shQuoteHarness(entry.NPM+"@latest") + " >&2"
	case "npm":
		if entry.NPM == "" || hs.installMeta == "" {
			return "", fmt.Errorf("missing npm prefix or package for %s", h)
		}
		updateCmd = fmt.Sprintf(`NPM_CONFIG_PREFIX=%s npm install -g %s >&2`,
			shQuoteHarness(hs.installMeta), shQuoteHarness(entry.NPM+"@latest"))
	case "uv":
		if hs.installMeta == "" {
			return "", fmt.Errorf("missing uv tool name for %s", h)
		}
		updateCmd = "uv tool upgrade " + shQuoteHarness(hs.installMeta) + " >&2"
	default:
		return "", fmt.Errorf("harness %s (%s) cannot be auto-updated", h, hs.InstallMethod)
	}

	script := fmt.Sprintf(`set -eu
export PATH="$HOME/.local/bin:$HOME/.opencode/bin:$HOME/.claude/local:$HOME/.codex/packages/standalone/current/bin:$HOME/.amp/bin:$HOME/.bun/bin:$HOME/.cargo/bin:$HOME/.npm-global/bin:$HOME/.local/share/pnpm:$HOME/Library/pnpm:$HOME/.local/share/mise/shims:$HOME/.nix-profile/bin:/run/current-system/sw/bin:/opt/homebrew/bin:/usr/local/bin:$PATH"
%s
BIN=%s
VER=""
if raw=$("$BIN" --version 2>/dev/null); then
  VER=$(printf '%%s\n' "$raw" | grep -v 'setlocale' | grep -E '[0-9]+\.[0-9]+\.[0-9]+' | head -n 1 || true)
fi
if [ -z "$VER" ]; then
  rp=$(readlink -f "$BIN" 2>/dev/null || readlink "$BIN" 2>/dev/null || true)
  case "$rp" in
    *[0-9].[0-9]*) VER="$rp" ;;
  esac
fi
printf 'BIN=%%s\nVER=%%s\n' "$BIN" "$VER"
`, updateCmd, shQuoteHarness(bin))
	return script, nil
}

func upgradeHarnessOnTarget(t *model.Target, hs HarnessVersionStatus, force bool) (launcher.HarnessInstallResult, error) {
	if hs.Status == "missing" || hs.InstallMethod == "installer" || hs.InstallMethod == "" {
		return remote.InstallHarness(t, hs.Harness, hs.Status != "missing" || force)
	}
	script, err := buildInPlaceUpgradeScript(hs, force)
	if err != nil {
		return launcher.HarnessInstallResult{}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	var cmd *exec.Cmd
	if t.IsLocal() {
		cmd = exec.CommandContext(ctx, "sh", "-s")
	} else {
		sshArgs := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=10", t.SSH, "sh -s"}
		cmd = exec.CommandContext(ctx, "ssh", sshArgs...)
	}
	cmd.Stdin = strings.NewReader(script)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		var kept []string
		for _, ln := range strings.Split(msg, "\n") {
			ln = strings.TrimSpace(ln)
			if ln != "" && !strings.Contains(ln, "setlocale") {
				kept = append(kept, ln)
			}
		}
		if len(kept) > 4 {
			kept = kept[len(kept)-4:]
		}
		if len(kept) > 0 {
			msg = strings.Join(kept, " | ")
		}
		return launcher.HarnessInstallResult{}, fmt.Errorf("%s (%s): %s", hs.Harness, hs.InstallMethod, msg)
	}
	res := launcher.HarnessInstallResult{
		OK:      true,
		Status:  "installed",
		Harness: hs.Harness,
		Bin:     hs.Binary,
	}
	for _, ln := range strings.Split(stdout.String(), "\n") {
		if k, v, ok := strings.Cut(ln, "="); ok {
			switch strings.TrimSpace(k) {
			case "BIN":
				if v = strings.TrimSpace(v); v != "" {
					res.Bin = v
				}
			case "VER":
				res.Version = strings.TrimSpace(v)
			}
		}
	}
	return res, nil
}
