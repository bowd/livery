package fleet

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/bowd/livery/internal/model"
	"github.com/bowd/livery/internal/remote"
)

type SkillshareTargetStatus struct {
	Target    string `json:"target"`
	SSH       string `json:"ssh"`
	IsLocal   bool   `json:"is_local"`
	Reachable bool   `json:"reachable"`
	Binary    string `json:"binary,omitempty"`
	Installed string `json:"installed,omitempty"`
	Latest    string `json:"latest,omitempty"`
	Status    string `json:"status"` // "up_to_date" | "outdated" | "missing" | "installed" | "unreachable"
	Error     string `json:"error,omitempty"`
}

type SkillshareHerdrModStatus struct {
	Installed bool   `json:"installed"`
	Dir       string `json:"dir,omitempty"`
	Version   string `json:"version,omitempty"`
	Latest    string `json:"latest,omitempty"`
	Status    string `json:"status"` // "up_to_date" | "outdated" | "not_installed"
}

type FleetSkillshareReport struct {
	CheckedAt          string                    `json:"checked_at"`
	Latest             string                    `json:"latest,omitempty"`
	Targets            []SkillshareTargetStatus  `json:"targets"`
	HerdrMod           *SkillshareHerdrModStatus `json:"herdr_mod,omitempty"`
	ReachableTargets   int                       `json:"reachable_targets"`
	UnreachableTargets int                       `json:"unreachable_targets"`
	TotalOutdated      int                       `json:"total_outdated"`
	TotalMissing       int                       `json:"total_missing"`
	ActionNeeded       int                       `json:"action_needed"`
}

type SkillshareUpdateAction struct {
	Target string `json:"target"` // target ID or "herdr-mod:skillshare"
	Kind   string `json:"kind"`   // "cli" | "herdr_mod"
	Action string `json:"action"` // "updated" | "installed" | "failed"
	From   string `json:"from,omitempty"`
	To     string `json:"to,omitempty"`
	Binary string `json:"binary,omitempty"`
	Error  string `json:"error,omitempty"`
}

type SkillshareUpdateOptions struct {
	Force bool
	NoMod bool
}

type FleetSkillshareUpdateReport struct {
	UpdatedAt    string                   `json:"updated_at"`
	Latest       string                   `json:"latest,omitempty"`
	Actions      []SkillshareUpdateAction `json:"actions"`
	UpdatedCount int                      `json:"updated_count"`
	FailedCount  int                      `json:"failed_count"`
	After        FleetSkillshareReport    `json:"after"`
}

var herdrModVersionRe = regexp.MustCompile(`VERSION\s*=\s*["']([^"']+)["']`)

func parseHerdrModVersionJS(raw string) string {
	m := herdrModVersionRe.FindStringSubmatch(raw)
	if len(m) >= 2 {
		return ExtractSemver(m[1])
	}
	return ""
}

func herdrSkillshareModDir() string {
	if h := strings.TrimSpace(os.Getenv("HERDR_APP_HOME")); h != "" {
		return filepath.Join(model.ExpandHome(h), "mods", "skillshare")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "herdr-app", "mods", "skillshare")
}

// CheckLocalSkillshareHerdrMod inspects whether runkids/skillshare's Herdr panel mod is installed locally.
func CheckLocalSkillshareHerdrMod(latest string) *SkillshareHerdrModStatus {
	dir := herdrSkillshareModDir()
	verFile := filepath.Join(dir, "version.js")
	b, err := os.ReadFile(verFile)
	if err != nil {
		return &SkillshareHerdrModStatus{Installed: false, Dir: dir, Latest: latest, Status: "not_installed"}
	}
	ver := parseHerdrModVersionJS(string(b))
	st := "up_to_date"
	if latest != "" && ver != "" && CompareSemver(ver, latest) < 0 {
		st = "outdated"
	} else if ver == "" {
		st = "outdated"
	}
	return &SkillshareHerdrModStatus{
		Installed: true,
		Dir:       dir,
		Version:   ver,
		Latest:    latest,
		Status:    st,
	}
}

// FetchLatestSkillshareVersion resolves the latest published tag from github.com/runkids/skillshare.
func FetchLatestSkillshareVersion(ctx context.Context) string {
	noRedirectClient := &http.Client{
		Timeout: 6 * time.Second,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, "https://github.com/runkids/skillshare/releases/latest", nil)
	if err == nil {
		req.Header.Set("User-Agent", "livery-cli/0.1")
		if resp, err := noRedirectClient.Do(req); err == nil {
			resp.Body.Close()
			loc := resp.Header.Get("Location")
			if idx := strings.LastIndex(loc, "/tag/"); idx >= 0 {
				if v := ExtractSemver(loc[idx+5:]); v != "" {
					return v
				}
			}
		}
	}
	// Fallback to system curl (uses OS trust store under CGO_ENABLED=0)
	out, err := exec.CommandContext(ctx, "curl", "-fsSLI", "--max-time", "6", "-o", "/dev/null", "-w", "%{url_effective}", "https://github.com/runkids/skillshare/releases/latest").Output()
	if err == nil {
		loc := strings.TrimSpace(string(out))
		if idx := strings.LastIndex(loc, "/tag/"); idx >= 0 {
			return ExtractSemver(loc[idx+5:])
		}
	}
	return ""
}

func probeSkillshareOnTarget(t *model.Target) (reachable bool, bin string, ver string, errStr string) {
	explicit := strings.TrimSpace(t.SkillshareBin)
	explicitExpr := ""
	if explicit != "" {
		if strings.HasPrefix(explicit, "~/") {
			explicitExpr = `"$HOME/` + strings.TrimPrefix(explicit, "~/") + `"`
		} else {
			explicitExpr = `'` + strings.ReplaceAll(explicit, `'`, `'"'"'`) + `'`
		}
	}
	script := fmt.Sprintf(`set -u
export PATH="$HOME/.local/bin:$HOME/.nix-profile/bin:/etc/profiles/per-user/${USER:-}/bin:/run/current-system/sw/bin:/opt/homebrew/bin:/usr/local/bin:$PATH"
EXPLICIT=%s
BIN=""
if [ -n "$EXPLICIT" ] && [ -x "$EXPLICIT" ]; then
  BIN="$EXPLICIT"
else
  for p in "$HOME/.local/bin/skillshare" "$HOME/.nix-profile/bin/skillshare" "/etc/profiles/per-user/${USER:-}/bin/skillshare" /opt/homebrew/bin/skillshare /usr/local/bin/skillshare /run/current-system/sw/bin/skillshare; do
    if [ -f "$p" ] && [ -x "$p" ]; then
      BIN="$p"
      break
    fi
  done
  if [ -z "$BIN" ] && command -v skillshare >/dev/null 2>&1; then
    BIN=$(command -v skillshare)
  fi
fi
if [ -n "$BIN" ]; then
  VER=$("$BIN" --version 2>&1 | head -n 1 || true)
  printf 'BIN=%%s\nVER=%%s\n' "$BIN" "$VER"
else
  printf 'BIN=\nVER=\n'
fi
`, explicitExpr)
	if explicitExpr == "" {
		script = strings.Replace(script, "EXPLICIT=", `EXPLICIT=""`, 1)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var cmd *exec.Cmd
	if t.IsLocal() {
		cmd = exec.CommandContext(ctx, "sh", "-s")
		cmd.Env = os.Environ()
		if t.Home != "" {
			cmd.Env = append(cmd.Env, "HOME="+t.Home)
		}
	} else {
		sshArgs := []string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=5", "-o", "ServerAliveInterval=5", "-o", "ServerAliveCountMax=1", t.SSH, "sh -s"}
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
		if len(kept) > 0 {
			msg = strings.Join(kept, "; ")
		}
		return false, "", "", msg
	}
	kv := map[string]string{}
	for _, ln := range strings.Split(stdout.String(), "\n") {
		if k, v, ok := strings.Cut(ln, "="); ok {
			kv[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	return true, kv["BIN"], ExtractSemver(kv["VER"]), ""
}

// CheckFleetSkillshare probes upstream latest skillshare and every target in parallel.
func CheckFleetSkillshare(repo *model.Repo, targets []*model.Target) FleetSkillshareReport {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	latest := FetchLatestSkillshareVersion(ctx)
	return checkFleetSkillshareWithLatest(targets, latest, true)
}

func checkFleetSkillshareWithLatest(targets []*model.Target, latest string, includeMod bool) FleetSkillshareReport {
	type rawRes struct {
		reachable bool
		bin       string
		ver       string
		errStr    string
	}
	raws := make([]rawRes, len(targets))
	var wg sync.WaitGroup
	for i, t := range targets {
		wg.Add(1)
		go func(idx int, tgt *model.Target) {
			defer wg.Done()
			r, b, v, e := probeSkillshareOnTarget(tgt)
			raws[idx] = rawRes{reachable: r, bin: b, ver: v, errStr: e}
		}(i, t)
	}
	wg.Wait()

	rep := FleetSkillshareReport{
		CheckedAt: time.Now().UTC().Format(time.RFC3339),
		Latest:    latest,
		Targets:   make([]SkillshareTargetStatus, 0, len(targets)),
	}
	for i, t := range targets {
		rr := raws[i]
		ts := SkillshareTargetStatus{
			Target:    t.ID,
			SSH:       t.SSH,
			IsLocal:   t.IsLocal(),
			Reachable: rr.reachable,
			Binary:    rr.bin,
			Installed: rr.ver,
			Latest:    latest,
			Error:     rr.errStr,
		}
		if !rr.reachable {
			ts.Status = "unreachable"
			rep.UnreachableTargets++
			rep.Targets = append(rep.Targets, ts)
			continue
		}
		rep.ReachableTargets++
		if rr.bin == "" {
			ts.Status = "missing"
			rep.TotalMissing++
		} else if latest != "" {
			if CompareSemver(rr.ver, latest) < 0 {
				ts.Status = "outdated"
				rep.TotalOutdated++
			} else {
				ts.Status = "up_to_date"
			}
		} else {
			ts.Status = "installed"
		}
		rep.Targets = append(rep.Targets, ts)
	}
	rep.ActionNeeded = rep.TotalOutdated + rep.TotalMissing
	if includeMod {
		modSt := CheckLocalSkillshareHerdrMod(latest)
		rep.HerdrMod = modSt
		if modSt != nil && modSt.Installed && modSt.Status == "outdated" {
			rep.ActionNeeded++
		}
	}
	return rep
}

// UpdateLocalSkillshareHerdrMod updates ~/.config/herdr-app/mods/skillshare from the latest release tag
// without modifying any user layout or unrelated mod.
func UpdateLocalSkillshareHerdrMod(latest string) (string, error) {
	dir := herdrSkillshareModDir()
	if _, err := os.Stat(dir); err != nil {
		return "", fmt.Errorf("skillshare Herdr mod not installed at %s", dir)
	}
	tag := strings.TrimSpace(latest)
	if tag == "" {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		tag = FetchLatestSkillshareVersion(ctx)
	}
	if tag == "" {
		return "", fmt.Errorf("could not resolve latest runkids/skillshare release tag")
	}
	if !strings.HasPrefix(tag, "v") {
		tag = "v" + tag
	}
	script := fmt.Sprintf(`set -eu
TAG=%q
MOD_DIR=%q
TMP=$(mktemp -d)
trap 'rm -rf "$TMP"' EXIT
git clone --depth 1 --branch "$TAG" --filter=blob:none --sparse -q https://github.com/runkids/skillshare.git "$TMP/repo"
git -C "$TMP/repo" sparse-checkout set herdr/skillshare/mods/skillshare
SRC="$TMP/repo/herdr/skillshare/mods/skillshare"
[ -f "$SRC/main.js" ] || { echo "release $TAG missing herdr/skillshare/mods/skillshare/main.js" >&2; exit 1; }
mkdir -p "$MOD_DIR/icons"
if [ -d "$SRC/icons" ]; then
  cp -R "$SRC/icons/." "$MOD_DIR/icons/"
fi
for f in channel.js jobs.js loader.js mark.svg mod.json model.js operations.js; do
  [ -f "$SRC/$f" ] && cp "$SRC/$f" "$MOD_DIR/$f"
done
cp "$SRC/main.js" "$MOD_DIR/main.js"
[ -f "$SRC/version.js" ] && cp "$SRC/version.js" "$MOD_DIR/version.js"
`, tag, dir)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-s")
	cmd.Stdin = strings.NewReader(script)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("update skillshare Herdr mod to %s: %s", tag, msg)
	}
	b, _ := os.ReadFile(filepath.Join(dir, "version.js"))
	return parseHerdrModVersionJS(string(b)), nil
}

// UpdateFleetSkillshare updates outdated and missing skillshare CLI binaries across all reachable
// targets in parallel (always installing the SHA-256 verified standalone release binary) and, unless
// opts.NoMod is set, updates the local Herdr skillshare mod if installed and outdated.
func UpdateFleetSkillshare(repo *model.Repo, targets []*model.Target, opts SkillshareUpdateOptions) FleetSkillshareUpdateReport {
	before := CheckFleetSkillshare(repo, targets)
	targetByID := map[string]*model.Target{}
	for _, t := range targets {
		targetByID[t.ID] = t
	}

	type job struct {
		target  *model.Target
		fromVer string
		wasMiss bool
	}
	var jobs []job
	for _, ts := range before.Targets {
		if !ts.Reachable {
			continue
		}
		t := targetByID[ts.Target]
		if t == nil {
			continue
		}
		if opts.Force || ts.Status == "outdated" || ts.Status == "missing" {
			jobs = append(jobs, job{
				target:  t,
				fromVer: ts.Installed,
				wasMiss: ts.Status == "missing",
			})
		}
	}

	actions := make([]SkillshareUpdateAction, len(jobs))
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for i, jb := range jobs {
		wg.Add(1)
		go func(idx int, j job) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			res := remote.InstallSkillshare(j.target, "release")
			if ok, _ := res["ok"].(bool); !ok {
				actions[idx] = SkillshareUpdateAction{
					Target: j.target.ID,
					Kind:   "cli",
					Action: "failed",
					From:   j.fromVer,
					Error:  fmt.Sprint(res["error"]),
				}
				return
			}
			act := "updated"
			if j.wasMiss {
				act = "installed"
			}
			actions[idx] = SkillshareUpdateAction{
				Target: j.target.ID,
				Kind:   "cli",
				Action: act,
				From:   j.fromVer,
				To:     ExtractSemver(fmt.Sprint(res["version"])),
				Binary: fmt.Sprint(res["bin"]),
			}
		}(i, jb)
	}
	wg.Wait()

	sort.Slice(actions, func(i, j int) bool {
		return actions[i].Target < actions[j].Target
	})

	// Update local Herdr skillshare mod if installed and outdated (or forced)
	if !opts.NoMod && before.HerdrMod != nil && before.HerdrMod.Installed && (opts.Force || before.HerdrMod.Status == "outdated") {
		newVer, err := UpdateLocalSkillshareHerdrMod(before.Latest)
		if err != nil {
			actions = append(actions, SkillshareUpdateAction{
				Target: "herdr-mod:skillshare",
				Kind:   "herdr_mod",
				Action: "failed",
				From:   before.HerdrMod.Version,
				Error:  err.Error(),
			})
		} else {
			actions = append(actions, SkillshareUpdateAction{
				Target: "herdr-mod:skillshare",
				Kind:   "herdr_mod",
				Action: "updated",
				From:   before.HerdrMod.Version,
				To:     newVer,
				Binary: before.HerdrMod.Dir,
			})
		}
	}

	after := checkFleetSkillshareWithLatest(targets, before.Latest, true)
	out := FleetSkillshareUpdateReport{
		UpdatedAt: time.Now().UTC().Format(time.RFC3339),
		Latest:    before.Latest,
		Actions:   actions,
		After:     after,
	}
	for _, a := range actions {
		if a.Action == "failed" {
			out.FailedCount++
		} else {
			out.UpdatedCount++
		}
	}
	return out
}
