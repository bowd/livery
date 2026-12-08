package launcher

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/bowd/livery/internal/secrets"
)

type HarnessInstallResult struct {
	OK        bool   `json:"ok"`
	Status    string `json:"status"` // "present" | "installed"
	Harness   string `json:"harness"`
	Bin       string `json:"bin"`
	Version   string `json:"version"`
	Error     string `json:"error,omitempty"`
}

func NormalizeHarnessName(name string) string {
	h := strings.ToLower(strings.TrimSpace(name))
	if h == "antigravity" || h == "antigravity-cli" {
		return "agy"
	}
	return h
}

func CanInstallHarness(harness string) bool {
	switch NormalizeHarnessName(harness) {
	case "agy", "claude", "codex", "opencode", "openclaw":
		return true
	default:
		return false
	}
}

func AutoInstallEnabled(spec map[string]any) bool {
	if v := strings.TrimSpace(os.Getenv("LIVERY_NO_AUTO_INSTALL")); v == "1" || strings.EqualFold(v, "true") {
		return false
	}
	return boolVal(spec, "auto_install", true)
}

func DefaultBinaryForHarness(harness string) string {
	h := NormalizeHarnessName(harness)
	if drv, ok := Drivers[h]; ok {
		return drv.DefaultBinary()
	}
	return h
}

// HarnessInstallScript returns a self-contained POSIX sh script that checks whether a harness CLI
// is installed (skipping Livery shims) and, if missing or force==true, installs it into installDir
// (~/.local/bin by default) without requiring root privileges.
func HarnessInstallScript(harness, installDir string, force bool) (string, error) {
	h := NormalizeHarnessName(harness)
	if !CanInstallHarness(h) {
		return "", fmt.Errorf("unsupported harness installer %q", harness)
	}
	binName := DefaultBinaryForHarness(h)
	dirExpr := "$HOME/.local/bin"
	if strings.TrimSpace(installDir) != "" && installDir != "~/.local/bin" {
		if strings.HasPrefix(installDir, "~/") {
			dirExpr = "$HOME/" + strings.TrimPrefix(installDir, "~/")
		} else {
			dirExpr = installDir
		}
	}
	forceVal := "0"
	if force {
		forceVal = "1"
	}

	var body string
	switch h {
	case "agy":
		body = `
DOWNLOAD_BASE_URL="https://antigravity-cli-auto-updater-974169037036.us-central1.run.app"
case "$OS" in
  darwin|linux) ;;
  *) echo "unsupported OS for agy: $OS" >&2; exit 1 ;;
esac
PLATFORM="${OS}_${ARCH}"
if [ "$OS" = "linux" ]; then
  if [ -f /lib/libc.musl-x86_64.so.1 ] || [ -f /lib/libc.musl-aarch64.so.1 ] || ldd /bin/ls 2>&1 | grep -q musl; then
    PLATFORM="linux_${ARCH}_musl"
  elif [ ! -e /lib64/ld-linux-x86-64.so.2 ] && [ ! -e /lib/ld-linux-aarch64.so.1 ]; then
    # NixOS or minimal container without nix-ld/glibc loader: use static musl build
    PLATFORM="linux_${ARCH}_musl"
  fi
fi
echo "[livery] Fetching Antigravity CLI ($PLATFORM) manifest..." >&2
MANIFEST=$(fetch_stdout "$DOWNLOAD_BASE_URL/manifests/${PLATFORM}.json")
[ -n "$MANIFEST" ] || { echo "failed to fetch agy manifest for $PLATFORM" >&2; exit 1; }
VER=$(printf '%s\n' "$MANIFEST" | sed -n 's/.*"version"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n 1)
URL=$(printf '%s\n' "$MANIFEST" | sed -n 's/.*"url"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n 1)
SHA512=$(printf '%s\n' "$MANIFEST" | sed -n 's/.*"sha512"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n 1)
[ -n "$URL" ] && [ -n "$SHA512" ] || { echo "invalid agy manifest payload" >&2; exit 1; }
echo "[livery] Downloading Antigravity CLI v${VER}..." >&2
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
PAYLOAD="$TMP/agy.pkg"
fetch_file "$URL" "$PAYLOAD"
if command -v sha512sum >/dev/null 2>&1; then
  ACTUAL=$(sha512sum "$PAYLOAD" | awk '{print $1}')
else
  ACTUAL=$(shasum -a 512 "$PAYLOAD" | awk '{print $1}')
fi
[ "$ACTUAL" = "$SHA512" ] || { echo "SHA-512 checksum mismatch for agy ($ACTUAL != $SHA512)" >&2; exit 1; }
case "$URL" in
  *.tar.gz*)
    tar -xzf "$PAYLOAD" -C "$TMP" antigravity
    EXTRACTED="$TMP/antigravity"
    ;;
  *)
    EXTRACTED="$PAYLOAD"
    ;;
esac
mkdir -p "$INSTALL_DIR"
STAGE="$INSTALL_DIR/.agy.tmp.$$"
cp "$EXTRACTED" "$STAGE"
chmod 755 "$STAGE"
if [ "$OS" = "darwin" ]; then
  xattr -d com.apple.quarantine "$STAGE" 2>/dev/null || true
fi
mv -f "$STAGE" "$INSTALL_DIR/agy"
"$INSTALL_DIR/agy" install --dir "$INSTALL_DIR" --skip-path --skip-aliases >/dev/null 2>&1 || true
FINAL_BIN="$INSTALL_DIR/agy"
`
	case "claude":
		body = `
command -v bash >/dev/null 2>&1 || { echo "bash is required to run official Claude Code installer" >&2; exit 1; }
echo "[livery] Installing Claude Code via https://claude.ai/install.sh..." >&2
fetch_stdout "https://claude.ai/install.sh" | bash >&2
mkdir -p "$INSTALL_DIR"
if [ ! -x "$INSTALL_DIR/claude" ] && [ -x "$HOME/.claude/local/claude" ]; then
  ln -sf "$HOME/.claude/local/claude" "$INSTALL_DIR/claude"
fi
FINAL_BIN=$(find_existing "claude" || echo "$INSTALL_DIR/claude")
`
	case "codex":
		body = `
case "$ARCH" in
  amd64) RUST_ARCH="x86_64" ;;
  arm64) RUST_ARCH="aarch64" ;;
esac
case "$OS" in
  linux) TARGET="${RUST_ARCH}-unknown-linux-musl" ;;
  darwin) TARGET="${RUST_ARCH}-apple-darwin" ;;
  *) echo "unsupported OS for codex: $OS" >&2; exit 1 ;;
esac
LATEST=$(curl -fsSI "https://github.com/openai/codex/releases/latest" | grep -i '^location:' | sed 's/.*tag\/\([^[:space:]]*\).*/\1/' | tr -d '\r')
[ -n "$LATEST" ] || { echo "could not resolve latest openai/codex release tag" >&2; exit 1; }
VER=${LATEST#rust-v}
VER=${VER#v}
PKG_ASSET="codex-package-${TARGET}.tar.gz"
PKG_URL="https://github.com/openai/codex/releases/download/${LATEST}/${PKG_ASSET}"
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
mkdir -p "$INSTALL_DIR"
echo "[livery] Downloading Codex standalone package (${LATEST}, ${PKG_ASSET})..." >&2
if fetch_file "$PKG_URL" "$TMP/$PKG_ASSET" 2>/dev/null; then
  REL_ROOT="$HOME/.codex/packages/standalone/releases"
  REL_DIR="$REL_ROOT/${VER}-${TARGET}"
  STAGE_DIR="$REL_ROOT/.stage-${VER}-${TARGET}.$$"
  OLD_DIR="$REL_ROOT/.old-${VER}-${TARGET}.$$"
  mkdir -p "$STAGE_DIR"
  tar -xzf "$TMP/$PKG_ASSET" -C "$STAGE_DIR"
  [ -x "$STAGE_DIR/bin/codex" ] || { echo "codex-package archive missing bin/codex" >&2; exit 1; }
  ln -snf "bin/codex" "$STAGE_DIR/codex"
  if [ "$OS" = "darwin" ]; then
    xattr -dr com.apple.quarantine "$STAGE_DIR" 2>/dev/null || true
  fi
  if [ -e "$REL_DIR" ]; then
    mv "$REL_DIR" "$OLD_DIR"
  fi
  mv "$STAGE_DIR" "$REL_DIR"
  rm -rf "$OLD_DIR"
  CUR_LINK="$HOME/.codex/packages/standalone/current"
  TMP_CUR="$HOME/.codex/packages/standalone/.current.$$"
  ln -snf "$REL_DIR" "$TMP_CUR"
  mv -Tf "$TMP_CUR" "$CUR_LINK" 2>/dev/null || { rm -f "$CUR_LINK"; mv "$TMP_CUR" "$CUR_LINK"; }
  for b in "$CUR_LINK"/bin/*; do
    [ -f "$b" ] && [ -x "$b" ] || continue
    bn=$(basename "$b")
    TMP_L="$INSTALL_DIR/.${bn}.tmp.$$"
    ln -snf "$CUR_LINK/bin/$bn" "$TMP_L"
    mv -f "$TMP_L" "$INSTALL_DIR/$bn"
  done
  # Keep current release + 1 previous release to avoid unbounded disk growth
  ls -1dt "$REL_ROOT"/* 2>/dev/null | grep -v '/\.stage-' | grep -v '/\.old-' | tail -n +3 | while IFS= read -r old; do
    if [ -n "$old" ] && [ "$old" != "$REL_DIR" ]; then
      rm -rf "$old"
    fi
  done || true
else
  ASSET="codex-${TARGET}.tar.gz"
  URL="https://github.com/openai/codex/releases/download/${LATEST}/${ASSET}"
  echo "[livery] Fallback: downloading Codex binary (${LATEST}, ${ASSET})..." >&2
  fetch_file "$URL" "$TMP/$ASSET"
  mkdir -p "$TMP/ex"
  tar -xzf "$TMP/$ASSET" -C "$TMP/ex"
  EX_BIN=$(find "$TMP/ex" -maxdepth 2 -type f | head -n 1)
  [ -n "$EX_BIN" ] || { echo "codex archive contained no binary" >&2; exit 1; }
  STAGE="$INSTALL_DIR/.codex.tmp.$$"
  cp "$EX_BIN" "$STAGE"
  chmod 755 "$STAGE"
  if [ "$OS" = "darwin" ]; then
    xattr -d com.apple.quarantine "$STAGE" 2>/dev/null || true
  fi
  mv -f "$STAGE" "$INSTALL_DIR/codex"
fi
FINAL_BIN="$INSTALL_DIR/codex"
`
	case "opencode":
		body = `
command -v bash >/dev/null 2>&1 || { echo "bash is required to run official OpenCode installer" >&2; exit 1; }
echo "[livery] Installing OpenCode v2 via https://opencode.ai/v2/install..." >&2
fetch_stdout "https://opencode.ai/v2/install" | bash -s -- --no-modify-path >&2
mkdir -p "$INSTALL_DIR"
if [ -x "$HOME/.opencode/bin/opencode" ] && [ "$INSTALL_DIR" != "$HOME/.opencode/bin" ]; then
  if [ ! -e "$INSTALL_DIR/opencode" ] || [ -L "$INSTALL_DIR/opencode" ]; then
    ln -sf "$HOME/.opencode/bin/opencode" "$INSTALL_DIR/opencode"
  fi
fi
FINAL_BIN=$(find_existing "opencode" || echo "$INSTALL_DIR/opencode")
`
	case "openclaw":
		body = `
command -v npm >/dev/null 2>&1 || { echo "npm is required to install openclaw (npm install -g openclaw)" >&2; exit 1; }
echo "[livery] Installing OpenClaw into $HOME/.local via npm..." >&2
mkdir -p "$HOME/.local/bin"
NPM_CONFIG_PREFIX="$HOME/.local" npm install -g openclaw >&2
FINAL_BIN=$(find_existing "openclaw" || echo "$INSTALL_DIR/openclaw")
`
	}

	script := fmt.Sprintf(`set -eu
HARNESS=%q
BIN_NAME=%q
INSTALL_DIR="%s"
FORCE=%q
export PATH="$INSTALL_DIR:$HOME/.local/bin:$HOME/.opencode/bin:$HOME/.claude/local:/opt/homebrew/bin:/usr/local/bin:$PATH"

is_real_bin() {
  p="$1"
  [ -f "$p" ] && [ -x "$p" ] || return 1
  if head -c 256 "$p" 2>/dev/null | grep -q "Managed by livery"; then
    return 1
  fi
  return 0
}

find_existing() {
  name="$1"
  IFS=:
  for d in $PATH; do
    [ -n "$d" ] || continue
    if is_real_bin "$d/$name"; then
      printf '%%s\n' "$d/$name"
      return 0
    fi
  done
  unset IFS
  return 1
}

if [ "$FORCE" != "1" ]; then
  if FOUND=$(find_existing "$BIN_NAME"); then
    VER=$("$FOUND" --version 2>&1 | head -n 1 || true)
    printf 'OK=1\nSTATUS=present\nHARNESS=%%s\nBIN=%%s\nVER=%%s\n' "$HARNESS" "$FOUND" "$VER"
    exit 0
  fi
fi

OS=$(uname -s | tr '[:upper:]' '[:lower:]')
MACH=$(uname -m | tr '[:upper:]' '[:lower:]')
case "$MACH" in
  x86_64|amd64) ARCH=amd64 ;;
  arm64|aarch64) ARCH=arm64 ;;
  *) echo "unsupported architecture: $MACH" >&2; exit 1 ;;
esac

fetch_stdout() {
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL "$1"
  elif command -v wget >/dev/null 2>&1; then
    wget -q -O - "$1"
  else
    echo "curl or wget is required" >&2
    exit 1
  fi
}

fetch_file() {
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL -o "$2" "$1"
  elif command -v wget >/dev/null 2>&1; then
    wget -q -O "$2" "$1"
  else
    echo "curl or wget is required" >&2
    exit 1
  fi
}
%s
[ -x "$FINAL_BIN" ] || { echo "installation finished but $FINAL_BIN is not executable" >&2; exit 1; }
VER=$("$FINAL_BIN" --version 2>&1 | head -n 1 || true)
printf 'OK=1\nSTATUS=installed\nHARNESS=%%s\nBIN=%%s\nVER=%%s\n' "$HARNESS" "$FINAL_BIN" "$VER"
`, h, binName, dirExpr, forceVal, body)

	return script, nil
}

func ParseHarnessInstallOutput(harness, stdout string) HarnessInstallResult {
	kv := map[string]string{}
	for _, ln := range strings.Split(stdout, "\n") {
		if k, v, ok := strings.Cut(ln, "="); ok {
			kv[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	h := kv["HARNESS"]
	if h == "" {
		h = NormalizeHarnessName(harness)
	}
	return HarnessInstallResult{
		OK:      kv["OK"] == "1",
		Status:  kv["STATUS"],
		Harness: h,
		Bin:     kv["BIN"],
		Version: kv["VER"],
	}
}

// InstallHarnessLocal installs (or verifies) a harness CLI on the local machine.
func InstallHarnessLocal(harness, installDir string, logOut io.Writer, force bool) (HarnessInstallResult, error) {
	if installDir == "" {
		installDir = BinDir()
	} else {
		installDir = secrets.ExpandPath(installDir)
	}
	script, err := HarnessInstallScript(harness, installDir, force)
	if err != nil {
		return HarnessInstallResult{Harness: harness, Error: err.Error()}, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-s")
	cmd.Stdin = strings.NewReader(script)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	if logOut != nil {
		cmd.Stderr = io.MultiWriter(&stderr, logOut)
	} else {
		cmd.Stderr = &stderr
	}
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return HarnessInstallResult{Harness: NormalizeHarnessName(harness), Error: msg}, fmt.Errorf("install %s: %s", harness, msg)
	}
	res := ParseHarnessInstallOutput(harness, stdout.String())
	if !res.OK {
		return res, fmt.Errorf("install %s did not report OK", harness)
	}
	return res, nil
}
