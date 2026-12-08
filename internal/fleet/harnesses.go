package fleet

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/bowd/livery/internal/launcher"
	"github.com/bowd/livery/internal/model"
)

var semverExtractRe = regexp.MustCompile(`(\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?)`)

// ExtractSemver extracts the first X.Y.Z semver token from arbitrary CLI --version output.
func ExtractSemver(raw string) string {
	m := semverExtractRe.FindStringSubmatch(raw)
	if len(m) >= 2 {
		return m[1]
	}
	return strings.TrimSpace(raw)
}

// CompareSemver compares two X.Y.Z versions: -1 if a < b, 0 if equal, +1 if a > b.
func CompareSemver(a, b string) int {
	pa, oka := parseSemverCore(a)
	pb, okb := parseSemverCore(b)
	if !oka || !okb {
		if a == b {
			return 0
		}
		return -1
	}
	for i := 0; i < 3; i++ {
		if pa[i] < pb[i] {
			return -1
		}
		if pa[i] > pb[i] {
			return 1
		}
	}
	return 0
}

func parseSemverCore(s string) ([3]int, bool) {
	s = ExtractSemver(strings.TrimPrefix(strings.TrimSpace(s), "v"))
	if idx := strings.IndexByte(s, '-'); idx >= 0 {
		s = s[:idx]
	}
	parts := strings.Split(s, ".")
	if len(parts) < 3 {
		return [3]int{}, false
	}
	var out [3]int
	for i := 0; i < 3; i++ {
		n, err := strconv.Atoi(parts[i])
		if err != nil {
			return [3]int{}, false
		}
		out[i] = n
	}
	return out, true
}

// HarnessCatalogEntry describes a coding-agent harness CLI for fleet discovery and version checks.
type HarnessCatalogEntry struct {
	Name         string   // canonical ID (e.g. "claude", "codex", "agy", "opencode", "omp", "cursor")
	Binaries     []string // candidate executable names (checked in order)
	AutoDiscover bool     // include automatically when found installed (even if not in TargetHarnesses)
	NPM          string   // optional npm package name for latest version check
	GitHubRepo   string   // optional owner/repo for GitHub releases/latest check
}

// DiscoverableHarnesses lists known coding-agent harness CLIs.
// Entries with AutoDiscover=true are shown whenever installed on a host (without marking
// unconfigured ones as missing). Entries with AutoDiscover=false (like openclaw) are only
// checked when explicitly configured on a target or requested by name.
var DiscoverableHarnesses = []HarnessCatalogEntry{
	{Name: "agy", Binaries: []string{"agy"}, AutoDiscover: true},
	{Name: "claude", Binaries: []string{"claude"}, AutoDiscover: true},
	{Name: "codex", Binaries: []string{"codex"}, AutoDiscover: true, GitHubRepo: "openai/codex"},
	{Name: "opencode", Binaries: []string{"opencode"}, AutoDiscover: true, GitHubRepo: "anomalyco/opencode"},
	{Name: "omp", Binaries: []string{"omp"}, AutoDiscover: true, GitHubRepo: "can1357/oh-my-pi", NPM: "@oh-my-pi/pi-coding-agent"},
	{Name: "pi", Binaries: []string{"pi"}, AutoDiscover: true, NPM: "@mariozechner/pi-coding-agent"},
	{Name: "cursor", Binaries: []string{"cursor-agent"}, AutoDiscover: true},
	{Name: "gemini", Binaries: []string{"gemini"}, AutoDiscover: true, NPM: "@google/gemini-cli"},
	{Name: "amp", Binaries: []string{"amp"}, AutoDiscover: true, NPM: "@sourcegraph/amp"},
	{Name: "openclaw", Binaries: []string{"openclaw"}, AutoDiscover: false, NPM: "openclaw"},
}

var discoverableByName = func() map[string]HarnessCatalogEntry {
	m := make(map[string]HarnessCatalogEntry, len(DiscoverableHarnesses))
	for _, e := range DiscoverableHarnesses {
		m[e.Name] = e
	}
	return m
}()

var (
	cursorVersionRe   = regexp.MustCompile(`202\d\.\d{2}\.\d{2}-[0-9a-f]{6,}`)
	jsonVersionFieldRe = regexp.MustCompile(`"version"\s*:\s*"([^"]+)"`)
)

func candidateBinariesForHarness(h string) []string {
	if e, ok := discoverableByName[h]; ok && len(e.Binaries) > 0 {
		return e.Binaries
	}
	return []string{launcher.DefaultBinaryForHarness(h)}
}

// FetchLatestHarnessVersions queries upstream release endpoints concurrently for core harnesses
// (claude, agy, codex, opencode, skillshare) plus any requested extra discovered harnesses.
func FetchLatestHarnessVersions(ctx context.Context, extra ...string) map[string]string {
	keys := []string{"claude", "agy", "codex", "opencode", "skillshare"}
	seen := map[string]bool{}
	for _, k := range keys {
		seen[k] = true
	}
	for _, k := range extra {
		k = launcher.NormalizeHarnessName(k)
		if k != "" && !seen[k] {
			seen[k] = true
			keys = append(keys, k)
		}
	}
	return fetchLatestHarnessVersionsFor(ctx, keys)
}

func fetchLatestHarnessVersionsFor(ctx context.Context, keys []string) map[string]string {
	if len(keys) == 0 {
		return map[string]string{}
	}
	type res struct {
		k, v string
	}
	noRedirectClient := &http.Client{
		Timeout: 3 * time.Second,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	stdClient := &http.Client{Timeout: 3 * time.Second}

	fetchGitHubLatestVal := func(repoPath string) string {
		targetURL := "https://github.com/" + repoPath + "/releases/latest"
		for hop := 0; hop < 4; hop++ {
			req, err := http.NewRequestWithContext(ctx, http.MethodHead, targetURL, nil)
			if err != nil {
				break
			}
			req.Header.Set("User-Agent", "livery-cli/0.1")
			resp, err := noRedirectClient.Do(req)
			if err != nil {
				break
			}
			resp.Body.Close()
			loc := resp.Header.Get("Location")
			if loc == "" {
				break
			}
			if idx := strings.LastIndex(loc, "/tag/"); idx >= 0 {
				return ExtractSemver(loc[idx+5:])
			}
			if strings.HasPrefix(loc, "https://github.com/") {
				targetURL = loc
				continue
			}
			break
		}
		// Fallback to system curl (follows repo-rename redirects and uses OS native TLS trust store)
		out, err := exec.CommandContext(ctx, "curl", "-fsSIL", "--max-time", "5", "-o", "/dev/null", "-w", "%{url_effective}", "https://github.com/"+repoPath+"/releases/latest").Output()
		if err == nil {
			eff := strings.TrimSpace(string(out))
			if idx := strings.LastIndex(eff, "/tag/"); idx >= 0 {
				return ExtractSemver(eff[idx+5:])
			}
		}
		return ""
	}

	fetchText := func(url string, limit int64) string {
		if limit <= 0 {
			limit = 4096
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err == nil {
			req.Header.Set("User-Agent", "livery-cli/0.1")
			if resp, err := stdClient.Do(req); err == nil {
				b, _ := io.ReadAll(io.LimitReader(resp.Body, limit))
				resp.Body.Close()
				if resp.StatusCode >= 200 && resp.StatusCode < 300 && len(b) > 0 {
					return string(b)
				}
			}
		}
		// Fallback to system curl (uses OS native trust store when built with CGO_ENABLED=0)
		out, err := exec.CommandContext(ctx, "curl", "-fsSL", "--max-time", "5", url).Output()
		if err != nil {
			return ""
		}
		if int64(len(out)) > limit {
			out = out[:limit]
		}
		return string(out)
	}

	fetchNPMLatestVal := func(pkg string) string {
		// Some npm manifests (e.g. openclaw) exceed 100KB, so allow 512KB and fall back to regex on truncation.
		raw := fetchText("https://registry.npmjs.org/"+pkg+"/latest", 512*1024)
		if raw == "" {
			return ""
		}
		var doc struct {
			Version string `json:"version"`
		}
		if json.Unmarshal([]byte(raw), &doc) == nil && doc.Version != "" {
			return ExtractSemver(doc.Version)
		}
		if m := jsonVersionFieldRe.FindStringSubmatch(raw); len(m) >= 2 {
			return ExtractSemver(m[1])
		}
		return ""
	}

	ch := make(chan res, len(keys))
	for _, key := range keys {
		k := key
		go func() {
			switch k {
			case "claude":
				ch <- res{k, ExtractSemver(fetchText("https://downloads.claude.ai/claude-code-releases/latest", 4096))}
			case "agy":
				raw := fetchText("https://antigravity-cli-auto-updater-974169037036.us-central1.run.app/manifests/linux_amd64.json", 8192)
				var doc struct {
					Version string `json:"version"`
				}
				_ = json.Unmarshal([]byte(raw), &doc)
				ch <- res{k, ExtractSemver(doc.Version)}
			case "opencode":
				raw := fetchText("https://opencode.ai/update/api/latest/cli/npm", 8192)
				var doc struct {
					Version string `json:"version"`
				}
				if json.Unmarshal([]byte(raw), &doc) == nil {
					if v := ExtractSemver(doc.Version); v != "" {
						ch <- res{k, v}
						return
					}
				}
				ch <- res{k, fetchGitHubLatestVal("anomalyco/opencode")}
			case "skillshare":
				ch <- res{k, fetchGitHubLatestVal("runkids/skillshare")}
			case "cursor":
				raw := fetchText("https://cursor.com/install", 32768)
				ch <- res{k, cursorVersionRe.FindString(raw)}
			default:
				entry, ok := discoverableByName[k]
				if !ok {
					ch <- res{k, ""}
					return
				}
				v := ""
				if entry.GitHubRepo != "" {
					v = fetchGitHubLatestVal(entry.GitHubRepo)
				}
				if v == "" && entry.NPM != "" {
					v = fetchNPMLatestVal(entry.NPM)
				}
				ch <- res{k, v}
			}
		}()
	}

	out := map[string]string{}
	for i := 0; i < len(keys); i++ {
		r := <-ch
		if r.v != "" {
			out[r.k] = r.v
		}
	}
	return out
}

type HarnessVersionStatus struct {
	Harness       string `json:"harness"`
	Binary        string `json:"binary,omitempty"`
	RealPath      string `json:"real_path,omitempty"`
	InstallMethod string `json:"install_method,omitempty"` // "installer" | "self" | "brew" | "mise-npm" | "bun" | "pnpm" | "npm" | "uv" | "nix" | "local-dev" | "unknown"
	Installed     string `json:"installed,omitempty"`
	Latest        string `json:"latest,omitempty"`
	Status        string `json:"status"` // "up_to_date" | "outdated" | "missing" | "installed"
	CanUpdate     bool   `json:"can_update"`
	installMeta   string
}

type TargetHarnessReport struct {
	Target         string                 `json:"target"`
	SSH            string                 `json:"ssh"`
	IsLocal        bool                   `json:"is_local"`
	Reachable      bool                   `json:"reachable"`
	Error          string                 `json:"error,omitempty"`
	Harnesses      []HarnessVersionStatus `json:"harnesses"`
	OutdatedCount  int                    `json:"outdated_count"`
	MissingCount   int                    `json:"missing_count"`
	UpdatableCount int                    `json:"updatable_count"`
}

type FleetHarnessReport struct {
	CheckedAt          string                `json:"checked_at"`
	Latest             map[string]string     `json:"latest"`
	Targets            []TargetHarnessReport `json:"targets"`
	ReachableTargets   int                   `json:"reachable_targets"`
	UnreachableTargets int                   `json:"unreachable_targets"`
	TotalOutdated      int                   `json:"total_outdated"`
	TotalMissing       int                   `json:"total_missing"`
	ActionNeeded       int                   `json:"action_needed"`
	RunningAgents      []RunningAgent        `json:"running_agents,omitempty"`
	StaleAgentsCount   int                   `json:"stale_agents_count"`
	ScheduledCount     int                   `json:"scheduled_restarts_count"`
}

type probedHarnessBin struct {
	bin  string
	real string
	ver  string
}

func probeHarnessesOnTarget(t *model.Target, harnesses []string) (bool, string, map[string]probedHarnessBin, string) {
	var checks []string
	for _, h := range harnesses {
		bins := candidateBinariesForHarness(h)
		var qbins []string
		for _, b := range bins {
			qbins = append(qbins, fmt.Sprintf("%q", b))
		}
		checks = append(checks, fmt.Sprintf(
			`if B=$(find_any %s); then R=$(resolve_real "$B"); V=$(probe_ver "$B" "$R"); printf 'BIN_%s=%%s\nREAL_%s=%%s\nVER_%s=%%s\n' "$B" "$R" "$V"; fi`,
			strings.Join(qbins, " "), h, h, h,
		))
	}
	script := `set -eu
export PATH="$HOME/.local/bin:$HOME/.opencode/bin:$HOME/.claude/local:$HOME/.codex/packages/standalone/current/bin:$HOME/.amp/bin:$HOME/.bun/bin:$HOME/.cargo/bin:$HOME/.npm-global/bin:$HOME/.local/share/pnpm:$HOME/Library/pnpm:$HOME/.local/share/mise/shims:$HOME/.nix-profile/bin:/run/current-system/sw/bin:/opt/homebrew/bin:/usr/local/bin:$PATH"
printf 'HOME=%s\n' "$HOME"
HAS_TIMEOUT=0
if command -v timeout >/dev/null 2>&1; then HAS_TIMEOUT=1; fi
resolve_real() {
  b="$1"
  case "$b" in
    */mise/shims/*)
      bn=$(basename "$b")
      if command -v mise >/dev/null 2>&1; then
        mw=$(mise which "$bn" 2>/dev/null || true)
        if [ -n "$mw" ] && [ -e "$mw" ]; then
          printf '%s' "$mw"
          return 0
        fi
      fi
      ;;
  esac
  readlink -f "$b" 2>/dev/null || readlink "$b" 2>/dev/null || printf '%s' "$b"
}
run_v() {
  if [ "$HAS_TIMEOUT" = "1" ]; then
    timeout 3 "$1" --version 2>/dev/null
  else
    "$1" --version 2>/dev/null
  fi
}
probe_ver() {
  b="$1"
  rp="${2:-}"
  out=""
  if raw=$(run_v "$b"); then
    out=$(printf '%s\n' "$raw" | grep -v 'setlocale' | head -n 5 || true)
  fi
  line=$(printf '%s\n' "$out" | grep -E '[0-9]+\.[0-9]+\.[0-9]+' | head -n 1 || true)
  if [ -z "$line" ] && [ -n "$rp" ]; then
    case "$rp" in
      *[0-9].[0-9]*) line="$rp" ;;
    esac
  fi
  if [ -z "$line" ]; then
    line=$(printf '%s\n' "$out" | head -n 1 || true)
  fi
  printf '%s' "$line" | tr '\r\n' '  '
}
find_real() {
  n="$1"
  IFS=:
  for d in $PATH; do
    [ -n "$d" ] || continue
    p="$d/$n"
    if [ -f "$p" ] && [ -x "$p" ]; then
      if ! head -c 256 "$p" 2>/dev/null | grep -q "Managed by livery"; then
        printf '%s\n' "$p"
        unset IFS
        return 0
      fi
    fi
  done
  unset IFS
  return 1
}
find_any() {
  for cand in "$@"; do
    if found=$(find_real "$cand"); then
      printf '%s\n' "$found"
      return 0
    fi
  done
  return 1
}
` + strings.Join(checks, "\n") + "\n"

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	var cmd *exec.Cmd
	if t.IsLocal() {
		cmd = exec.CommandContext(ctx, "sh", "-s")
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
		// Strip noisy setlocale lines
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
		return false, "", nil, msg
	}
	kv := map[string]string{}
	for _, ln := range strings.Split(stdout.String(), "\n") {
		if k, v, ok := strings.Cut(ln, "="); ok {
			kv[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	found := map[string]probedHarnessBin{}
	for _, h := range harnesses {
		if b := kv["BIN_"+h]; b != "" {
			found[h] = probedHarnessBin{
				bin:  b,
				real: kv["REAL_"+h],
				ver:  ExtractSemver(kv["VER_"+h]),
			}
		}
	}
	return true, kv["HOME"], found, ""
}

// CheckFleetHarnesses probes upstream latest versions and all targets in parallel.
func CheckFleetHarnesses(repo *model.Repo, targets []*model.Target, explicitHarnesses []string) FleetHarnessReport {
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	var latest map[string]string
	var latestWG sync.WaitGroup
	latestWG.Add(1)
	go func() {
		defer latestWG.Done()
		latest = FetchLatestHarnessVersions(ctx)
	}()

	results := make([]TargetHarnessReport, len(targets))
	var probeWG sync.WaitGroup
	type rawProbe struct {
		required  map[string]bool
		list      []string
		home      string
		reachable bool
		found     map[string]probedHarnessBin
		errStr    string
	}
	raws := make([]rawProbe, len(targets))

	for i, t := range targets {
		probeWG.Add(1)
		go func(idx int, tgt *model.Target) {
			defer probeWG.Done()
			req := map[string]bool{}
			var list []string
			if len(explicitHarnesses) > 0 {
				list = append(list, explicitHarnesses...)
				for _, h := range explicitHarnesses {
					req[h] = true
				}
			} else {
				seen := map[string]bool{}
				for _, h := range TargetHarnesses(repo, tgt) {
					req[h] = true
					if !seen[h] {
						seen[h] = true
						list = append(list, h)
					}
				}
				// Also discover primary coding-agent harnesses already installed on the host
				// (without reporting unconfigured ones as missing).
				for _, entry := range DiscoverableHarnesses {
					if entry.AutoDiscover && !seen[entry.Name] {
						seen[entry.Name] = true
						list = append(list, entry.Name)
					}
				}
				sort.Strings(list)
			}
			reach, homeDir, found, errStr := probeHarnessesOnTarget(tgt, list)
			raws[idx] = rawProbe{required: req, list: list, home: homeDir, reachable: reach, found: found, errStr: errStr}
		}(i, t)
	}

	latestWG.Wait()
	probeWG.Wait()

	// Fetch upstream latest versions for any extra discovered harnesses actually present on the fleet
	if latest == nil {
		latest = map[string]string{}
	}
	extraSeen := map[string]bool{}
	var extraKeys []string
	for _, rp := range raws {
		if !rp.reachable {
			continue
		}
		for h := range rp.found {
			if _, has := latest[h]; !has && !extraSeen[h] {
				if e, ok := discoverableByName[h]; ok && (e.GitHubRepo != "" || e.NPM != "" || h == "cursor") {
					extraSeen[h] = true
					extraKeys = append(extraKeys, h)
				}
			}
		}
	}
	if len(extraKeys) > 0 {
		exCtx, exCancel := context.WithTimeout(context.Background(), 8*time.Second)
		exLatest := fetchLatestHarnessVersionsFor(exCtx, extraKeys)
		exCancel()
		for _, k := range extraKeys {
			if v := exLatest[k]; v != "" {
				latest[k] = v
			}
		}
	}

	rep := FleetHarnessReport{
		CheckedAt: time.Now().UTC().Format(time.RFC3339),
		Latest:    latest,
		Targets:   make([]TargetHarnessReport, 0, len(targets)),
	}
	for i, t := range targets {
		rp := raws[i]
		tr := TargetHarnessReport{
			Target:    t.ID,
			SSH:       t.SSH,
			IsLocal:   t.IsLocal(),
			Reachable: rp.reachable,
			Error:     rp.errStr,
			Harnesses: []HarnessVersionStatus{},
		}
		if !rp.reachable {
			rep.UnreachableTargets++
			results[i] = tr
			rep.Targets = append(rep.Targets, tr)
			continue
		}
		rep.ReachableTargets++
		for _, h := range rp.list {
			lat := latest[h]
			info, ok := rp.found[h]
			if !ok {
				if !rp.required[h] {
					continue
				}
				canInst := launcher.CanInstallHarness(h)
				tr.MissingCount++
				if canInst {
					tr.UpdatableCount++
				}
				method := ""
				if canInst {
					method = "installer"
				}
				tr.Harnesses = append(tr.Harnesses, HarnessVersionStatus{
					Harness:       h,
					InstallMethod: method,
					Latest:        lat,
					Status:        "missing",
					CanUpdate:     canInst,
				})
				continue
			}
			det := detectInstallMethod(h, info.bin, info.real, rp.home)
			st := "installed"
			if lat != "" && info.ver != "" {
				if CompareSemver(info.ver, lat) < 0 {
					st = "outdated"
					tr.OutdatedCount++
					if det.CanUpdate {
						tr.UpdatableCount++
					}
				} else {
					st = "up_to_date"
				}
			}
			tr.Harnesses = append(tr.Harnesses, HarnessVersionStatus{
				Harness:       h,
				Binary:        info.bin,
				RealPath:      info.real,
				InstallMethod: det.Method,
				Installed:     info.ver,
				Latest:        lat,
				Status:        st,
				CanUpdate:     det.CanUpdate,
				installMeta:   det.Meta,
			})
		}
		rep.TotalOutdated += tr.OutdatedCount
		rep.TotalMissing += tr.MissingCount
		rep.ActionNeeded += tr.UpdatableCount
		rep.Targets = append(rep.Targets, tr)
	}
	agentsCtx, agentsCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer agentsCancel()
	rep.RunningAgents = CheckRunningAgents(agentsCtx, latest)
	for _, ra := range rep.RunningAgents {
		if ra.Stale {
			rep.StaleAgentsCount++
		}
		if ra.Scheduled != nil && (ra.Scheduled.Status == "waiting_idle" || ra.Scheduled.Status == "restarting") {
			rep.ScheduledCount++
		}
	}
	return rep
}

type HarnessUpdateAction struct {
	Target  string `json:"target"`
	Harness string `json:"harness"`
	Action  string `json:"action"` // "updated" | "installed" | "failed"
	From    string `json:"from,omitempty"`
	To      string `json:"to,omitempty"`
	Binary  string `json:"binary,omitempty"`
	Error   string `json:"error,omitempty"`
}

type FleetHarnessUpdateReport struct {
	UpdatedAt    string                `json:"updated_at"`
	Actions      []HarnessUpdateAction `json:"actions"`
	UpdatedCount int                   `json:"updated_count"`
	FailedCount  int                   `json:"failed_count"`
	After        FleetHarnessReport    `json:"after"`
}

// UpdateFleetHarnesses updates outdated and missing harnesses across reachable targets in parallel
// (or reinstalls all matching harnesses when force==true).
func UpdateFleetHarnesses(repo *model.Repo, targets []*model.Target, explicitHarnesses []string, force bool) FleetHarnessUpdateReport {
	before := CheckFleetHarnesses(repo, targets, explicitHarnesses)
	targetByID := map[string]*model.Target{}
	for _, t := range targets {
		targetByID[t.ID] = t
	}

	type job struct {
		target *model.Target
		status HarnessVersionStatus
	}
	var jobs []job
	for _, tr := range before.Targets {
		if !tr.Reachable {
			continue
		}
		t := targetByID[tr.Target]
		if t == nil {
			continue
		}
		for _, hs := range tr.Harnesses {
			if !hs.CanUpdate {
				continue
			}
			if force || hs.Status == "outdated" || hs.Status == "missing" {
				jobs = append(jobs, job{
					target: t,
					status: hs,
				})
			}
		}
	}

	actions := make([]HarnessUpdateAction, len(jobs))
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for i, jb := range jobs {
		wg.Add(1)
		go func(idx int, j job) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			res, err := upgradeHarnessOnTarget(j.target, j.status, force)
			if err != nil {
				actions[idx] = HarnessUpdateAction{
					Target:  j.target.ID,
					Harness: j.status.Harness,
					Action:  "failed",
					From:    j.status.Installed,
					Error:   err.Error(),
				}
				return
			}
			act := "updated"
			if j.status.Status == "missing" {
				act = "installed"
			}
			actions[idx] = HarnessUpdateAction{
				Target:  j.target.ID,
				Harness: j.status.Harness,
				Action:  act,
				From:    j.status.Installed,
				To:      ExtractSemver(res.Version),
				Binary:  res.Bin,
			}
		}(i, jb)
	}
	wg.Wait()

	sort.Slice(actions, func(i, j int) bool {
		if actions[i].Target != actions[j].Target {
			return actions[i].Target < actions[j].Target
		}
		return actions[i].Harness < actions[j].Harness
	})

	after := CheckFleetHarnesses(repo, targets, explicitHarnesses)
	out := FleetHarnessUpdateReport{
		UpdatedAt: time.Now().UTC().Format(time.RFC3339),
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
