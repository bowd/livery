package fleet

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/bowd/livery/internal/launcher"
)

type RunningAgent struct {
	Address          string            `json:"address"`
	Machine          string            `json:"machine,omitempty"`
	Where            string            `json:"where,omitempty"`
	Title            string            `json:"title,omitempty"`
	Harness          string            `json:"harness"`
	State            string            `json:"state"` // idle | done | working | blocked | unknown
	PID              int               `json:"pid"`
	CWD              string            `json:"cwd,omitempty"`
	RunningExe       string            `json:"running_exe,omitempty"`
	RunningVersion   string            `json:"running_version,omitempty"`
	InstalledVersion string            `json:"installed_version,omitempty"`
	LatestVersion    string            `json:"latest_version,omitempty"`
	Stale            bool              `json:"stale"`
	Reason           string            `json:"reason,omitempty"`
	SessionID        string            `json:"session_id,omitempty"`
	ResumeCmd        string            `json:"resume_cmd,omitempty"`
	Scheduled        *ScheduledRestart `json:"scheduled,omitempty"`
}

type ScheduledRestart struct {
	Address     string `json:"address"`
	NewAddress  string `json:"new_address,omitempty"`
	Harness     string `json:"harness,omitempty"`
	Where       string `json:"where,omitempty"`
	Mode        string `json:"mode"`   // wait-idle | force
	Status      string `json:"status"` // waiting_idle | restarting | done | failed | canceled
	WorkerPID   int    `json:"worker_pid,omitempty"`
	ScheduledAt string `json:"scheduled_at"`
	UpdatedAt   string `json:"updated_at"`
	SessionID   string `json:"session_id,omitempty"`
	ResumeCmd   string `json:"resume_cmd,omitempty"`
	Message     string `json:"message,omitempty"`
}

func restartsStatePath() string {
	if xdg := strings.TrimSpace(os.Getenv("XDG_STATE_HOME")); xdg != "" {
		return filepath.Join(xdg, "livery", "restarts.json")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "state", "livery", "restarts.json")
}

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || err == syscall.EPERM
}

var restartFileMu sync.Mutex

func LoadScheduledRestarts() map[string]*ScheduledRestart {
	restartFileMu.Lock()
	defer restartFileMu.Unlock()
	return loadScheduledRestartsUnlocked()
}

func loadScheduledRestartsUnlocked() map[string]*ScheduledRestart {
	out := map[string]*ScheduledRestart{}
	b, err := os.ReadFile(restartsStatePath())
	if err != nil {
		return out
	}
	var raw map[string]*ScheduledRestart
	if err := json.Unmarshal(b, &raw); err != nil {
		return out
	}
	now := time.Now()
	changed := false
	for addr, sr := range raw {
		if sr == nil {
			continue
		}
		// Mark orphaned waiting/restarting entries whose worker died as failed/stale and prune old completed entries (>10m)
		if sr.Status == "waiting_idle" || sr.Status == "restarting" {
			if sr.WorkerPID > 0 && !processAlive(sr.WorkerPID) {
				changed = true
				continue
			}
		} else {
			if ts, err := time.Parse(time.RFC3339, sr.UpdatedAt); err == nil && now.Sub(ts) > 10*time.Minute {
				changed = true
				continue
			}
		}
		out[addr] = sr
	}
	if changed {
		_ = saveScheduledRestartsUnlocked(out)
	}
	return out
}

func saveScheduledRestartsUnlocked(m map[string]*ScheduledRestart) error {
	p := restartsStatePath()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	tmp, err := os.CreateTemp(filepath.Dir(p), ".restarts-*.json")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	return os.Rename(tmpName, p)
}

func UpsertScheduledRestart(sr *ScheduledRestart) error {
	restartFileMu.Lock()
	defer restartFileMu.Unlock()
	m := loadScheduledRestartsUnlocked()
	sr.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
	if sr.ScheduledAt == "" {
		sr.ScheduledAt = sr.UpdatedAt
	}
	m[sr.Address] = sr
	return saveScheduledRestartsUnlocked(m)
}

func CancelScheduledRestart(addr string) int {
	restartFileMu.Lock()
	defer restartFileMu.Unlock()
	m := loadScheduledRestartsUnlocked()
	canceled := 0
	for k, sr := range m {
		if addr != "all" && k != addr {
			continue
		}
		if sr.Status == "waiting_idle" || sr.Status == "restarting" {
			if sr.WorkerPID > 0 && sr.WorkerPID != os.Getpid() {
				_ = syscall.Kill(sr.WorkerPID, syscall.SIGTERM)
			}
			sr.Status = "canceled"
			sr.Message = "canceled by user"
			sr.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
			canceled++
		}
		delete(m, k)
	}
	_ = saveScheduledRestartsUnlocked(m)
	return canceled
}

func findHCBinary() string {
	if p, err := exec.LookPath("hc"); err == nil {
		return p
	}
	home, _ := os.UserHomeDir()
	for _, c := range []string{
		filepath.Join(home, ".local", "bin", "hc"),
		"/opt/homebrew/bin/hc",
		"/usr/local/bin/hc",
	} {
		if st, err := os.Stat(c); err == nil && !st.IsDir() && st.Mode().Perm()&0o111 != 0 {
			return c
		}
	}
	return ""
}

func mapHerdrAgentToHarness(agentName, fgName string, fgArgv []string) string {
	check := func(s string) string {
		s = strings.ToLower(strings.TrimSpace(s))
		switch {
		case s == "claude" || s == "claude-code":
			return "claude"
		case s == "codex":
			return "codex"
		case s == "agy" || s == "antigravity":
			return "agy"
		case s == "opencode":
			return "opencode"
		case s == "openclaw":
			return "openclaw"
		}
		return ""
	}
	if h := check(agentName); h != "" {
		return h
	}
	if h := check(fgName); h != "" {
		return h
	}
	if len(fgArgv) > 0 {
		base := filepath.Base(fgArgv[0])
		if h := check(base); h != "" {
			return h
		}
		if strings.Contains(fgArgv[0], "/claude/versions/") {
			return "claude"
		}
	}
	return ""
}

type hcListOut struct {
	Terminals []struct {
		Address string `json:"address"`
		Agent   string `json:"agent"`
		CWD     string `json:"cwd"`
		State   string `json:"state"`
		Status  string `json:"status"`
		Where   string `json:"where"`
	} `json:"terminals"`
}

type hcGetOut struct {
	Address       string            `json:"address"`
	Argv          []string          `json:"argv"`
	CWD           string            `json:"cwd"`
	State         string            `json:"state"`
	Title         string            `json:"title"`
	PID           int               `json:"pid"`
	Parent        string            `json:"parent"`
	Name          string            `json:"name"`
	DieWithParent bool              `json:"die_with_parent"`
	Notify        bool              `json:"notify"`
	Keep          bool              `json:"keep"`
	Labels        map[string]string `json:"labels"`
	Foreground    *struct {
		Argv []string `json:"argv"`
		CWD  string   `json:"cwd"`
		Name string   `json:"name"`
		PID  int      `json:"pid"`
	} `json:"foreground"`
	Status *struct {
		App   string `json:"app"`
		State string `json:"state"`
		Msg   string `json:"msg"`
	} `json:"status"`
}

func hcGetTerminal(ctx context.Context, hcBin, addr string) (*hcGetOut, error) {
	out, err := exec.CommandContext(ctx, hcBin, "get", addr, "--json").Output()
	if err != nil {
		return nil, err
	}
	var doc hcGetOut
	if err := json.Unmarshal(out, &doc); err != nil {
		return nil, err
	}
	return &doc, nil
}

type machineProcProbe struct {
	Bins  map[string]binMeta
	Procs map[int]procMeta
}

type binMeta struct {
	Path    string
	Real    string
	Version string
	Mtime   int64
}

type procMeta struct {
	RealPID   int
	Exe       string
	AgeS      int64
	Start     int64
	SessionID string
	Profile   string
	Argv      []string
}

// parsePSEtime parses BSD/POSIX ps `etime` format: [[dd-]hh:]mm:ss into seconds.
func parsePSEtime(s string) int64 {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0
	}
	var days int64
	if dStr, rest, ok := strings.Cut(s, "-"); ok {
		days, _ = strconv.ParseInt(dStr, 10, 64)
		s = rest
	}
	parts := strings.Split(s, ":")
	var h, m, sec int64
	switch len(parts) {
	case 3:
		h, _ = strconv.ParseInt(parts[0], 10, 64)
		m, _ = strconv.ParseInt(parts[1], 10, 64)
		sec, _ = strconv.ParseInt(parts[2], 10, 64)
	case 2:
		m, _ = strconv.ParseInt(parts[0], 10, 64)
		sec, _ = strconv.ParseInt(parts[1], 10, 64)
	}
	return days*86400 + h*3600 + m*60 + sec
}

// EvaluateAgentStaleness determines whether a running agent PID is on an older binary than installed on disk.
func EvaluateAgentStaleness(harness, fgName string, pm procMeta, bm binMeta) (stale bool, runningVer string, reason string) {
	// 1. Try extracting an explicit semver from the running exe path or process name (e.g. claude/versions/2.1.332, codex/.../0.171.0-...)
	exe := strings.TrimSpace(pm.Exe)
	cleanExe := strings.TrimSuffix(exe, " (deleted)")
	if v := ExtractSemver(cleanExe); v != cleanExe && v != "" {
		if idx := strings.IndexByte(v, '-'); idx >= 0 {
			v = v[:idx]
		}
		runningVer = v
	} else if v := ExtractSemver(fgName); v != fgName && v != "" {
		if idx := strings.IndexByte(v, '-'); idx >= 0 {
			v = v[:idx]
		}
		runningVer = v
	}
	if runningVer != "" && bm.Version != "" {
		if CompareSemver(runningVer, bm.Version) < 0 {
			return true, runningVer, fmt.Sprintf("running %s, installed %s", runningVer, bm.Version)
		}
		return false, runningVer, ""
	}

	// 2. Unlinked or renamed old binary (Linux "(deleted)" or agy's ".<ts>.old")
	if strings.HasSuffix(exe, " (deleted)") {
		return true, "older", fmt.Sprintf("running unlinked binary (installed %s)", bm.Version)
	}
	if strings.HasSuffix(cleanExe, ".old") {
		return true, "older", fmt.Sprintf("running replaced binary .old (installed %s)", bm.Version)
	}
	if cleanExe != "" && bm.Real != "" && cleanExe != bm.Real && cleanExe != bm.Path {
		// Different binary path on disk — check if running exe is older or renamed
		if !strings.HasSuffix(cleanExe, "/"+launcher.DefaultBinaryForHarness(harness)) {
			return true, "older", fmt.Sprintf("running %s (installed %s)", filepath.Base(cleanExe), bm.Version)
		}
	}

	// 3. Fallback: process started before installed binary's mtime (by >10s) when no explicit version was found
	if pm.Start > 0 && bm.Mtime > 0 && pm.Start+10 < bm.Mtime {
		return true, "older", fmt.Sprintf("started before %s binary update (%s)", harness, time.Unix(bm.Mtime, 0).Format("Jan 2 15:04"))
	}

	if bm.Version != "" {
		return false, bm.Version, ""
	}
	return false, "", ""
}

func shellQuoteArg(s string) string {
	if s == "" {
		return "''"
	}
	for _, r := range s {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || strings.ContainsRune("@%+=:,./-_", r)) {
			return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
		}
	}
	return s
}

var (
	ansiEscapeRe     = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)
	claudeExitSessRe = regexp.MustCompile(`claude(?:\s+[^\n\r]*?)?\s+(?:--resume|-r)(?:=|\s+)([A-Za-z0-9][A-Za-z0-9._-]{7,})`)
	codexExitUUIDRe  = regexp.MustCompile(`codex(?:\s+[^\n\r]*?)?\s+resume\s+([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})`)
	codexExitAnyRe   = regexp.MustCompile(`To continue this session,\s*run:?\s*(?:\r?\n\s*)?codex(?:\s+[^\n\r]*?)?\s+resume\s+([A-Za-z0-9][A-Za-z0-9._-]{7,})`)
	agyExitSessRe    = regexp.MustCompile(`agy(?:\s+[^\n\r]*?)?\s+(?:--conversation|--resume|-r)(?:=|\s+)([A-Za-z0-9][A-Za-z0-9._-]{7,})`)
	openCodeExitRe   = regexp.MustCompile(`opencode(?:\s+[^\n\r]*?)?\s+(?:--session|-s)(?:=|\s+)([A-Za-z0-9][A-Za-z0-9._-]{7,})`)
)

func stripANSI(s string) string {
	return ansiEscapeRe.ReplaceAllString(s, "")
}

func lastSubmatch(re *regexp.Regexp, s string) string {
	all := re.FindAllStringSubmatch(s, -1)
	for i := len(all) - 1; i >= 0; i-- {
		if len(all[i]) > 1 {
			v := strings.TrimSpace(all[i][1])
			if v != "" && !strings.HasPrefix(v, "-") {
				return v
			}
		}
	}
	return ""
}

// ParseExitBannerSessionID extracts the exact session/conversation ID printed by a harness
// when it exits cleanly (e.g. `claude --resume <uuid>`, `codex resume <uuid>`, `agy --conversation=<uuid>`).
func ParseExitBannerSessionID(harness, screenText string) string {
	clean := stripANSI(screenText)
	switch harness {
	case "claude":
		return lastSubmatch(claudeExitSessRe, clean)
	case "codex":
		if id := lastSubmatch(codexExitUUIDRe, clean); id != "" {
			return id
		}
		return lastSubmatch(codexExitAnyRe, clean)
	case "agy":
		return lastSubmatch(agyExitSessRe, clean)
	case "opencode":
		return lastSubmatch(openCodeExitRe, clean)
	}
	return ""
}

// splitFlagValue parses either `--flag=value` or `--flag value`, returning (flag, val, consumedNext, hasVal).
func splitFlagValue(argv []string, i int) (flagName, val string, consumedNext, hasVal bool) {
	a := argv[i]
	if eq := strings.IndexByte(a, '='); eq > 0 {
		return a[:eq], a[eq+1:], false, true
	}
	if i+1 < len(argv) {
		return a, argv[i+1], true, true
	}
	return a, "", false, false
}

// ExtractArgvSessionID extracts an explicit session/conversation ID from a harness's argv if present.
func ExtractArgvSessionID(harness string, fgArgv []string) string {
	switch harness {
	case "claude":
		for i := 1; i < len(fgArgv); i++ {
			f, v, next, ok := splitFlagValue(fgArgv, i)
			if (f == "--resume" || f == "-r" || f == "--session-id") && ok && v != "" && !strings.HasPrefix(v, "-") {
				return v
			}
			if next && (f == "--permission-mode" || f == "--model" || f == "--effort" || f == "--agent" || f == "--add-dir" || f == "--mcp-config") {
				i++
			}
		}
	case "codex":
		for i := 1; i < len(fgArgv); i++ {
			if fgArgv[i] == "resume" {
				for j := i + 1; j < len(fgArgv); j++ {
					tok := fgArgv[j]
					if strings.HasPrefix(tok, "-") {
						if (tok == "-m" || tok == "--model" || tok == "-c" || tok == "--config" || tok == "-s" || tok == "--sandbox" || tok == "-a" || tok == "--ask-for-approval" || tok == "-C" || tok == "--cd" || tok == "-p" || tok == "--profile") && j+1 < len(fgArgv) {
							j++
						}
						continue
					}
					return tok
				}
				break
			}
		}
	case "agy":
		for i := 1; i < len(fgArgv); i++ {
			f, v, next, ok := splitFlagValue(fgArgv, i)
			if (f == "--conversation" || f == "--resume" || f == "-r") && ok && v != "" && !strings.HasPrefix(v, "-") {
				return v
			}
			if next && (f == "--mode" || f == "--model" || f == "--effort" || f == "--agent" || f == "--project" || f == "--add-dir") {
				i++
			}
		}
	case "opencode":
		for i := 1; i < len(fgArgv); i++ {
			f, v, next, ok := splitFlagValue(fgArgv, i)
			if (f == "--session" || f == "-s") && ok && v != "" && !strings.HasPrefix(v, "-") {
				return v
			}
			if next && (f == "--model" || f == "-m") {
				i++
			}
		}
	}
	return ""
}

func isLiveryInjectedCodexConfig(kv string) bool {
	return strings.HasPrefix(kv, "model_provider=") ||
		strings.HasPrefix(kv, "model_providers.") ||
		strings.HasPrefix(kv, "shell_environment_policy.")
}

// BuildResumeArgv constructs the argv slice to relaunch the harness preserving its Livery profile,
// permission/model flags, and resuming the exact sessionID when known (or --continue / resume --last).
func BuildResumeArgv(harness string, termArgv, fgArgv []string, sessionID string) []string {
	return BuildResumeArgvWithProfile(harness, termArgv, fgArgv, sessionID, "")
}

func liveryBaseForProfile(harness, prof string) []string {
	prof = strings.TrimSpace(prof)
	if prof == "" || strings.HasPrefix(prof, "-") {
		return nil
	}
	base := []string{"liv", harness, prof}
	if harness == "codex" {
		base = append(base, "--no-daemon")
	}
	return base
}

func extractLegacyShimProfile(harness, tok string) string {
	bn := filepath.Base(strings.Trim(tok, `"' ;&|`))
	prefix := harness + "-"
	if !strings.HasPrefix(bn, prefix) {
		return ""
	}
	prof := strings.TrimPrefix(bn, prefix)
	if prof == "" || strings.HasPrefix(prof, "-") || strings.ContainsAny(prof, "/\\ ") {
		return ""
	}
	// Avoid false positives on helper scripts like claude-code / codex-cli
	switch prof {
	case "code", "cli", "bin", "wrapper":
		return ""
	}
	return prof
}

// BuildResumeArgvWithProfile constructs the relaunch argv, preferring live process envProfile
// (probed from CLAUDE_CONFIG_DIR / CODEX_HOME / OPENCODE_CONFIG_DIR) over fgArgv markers and
// terminal startup argv so switching profiles inside a shell tab is always preserved accurately.
func BuildResumeArgvWithProfile(harness string, termArgv, fgArgv []string, sessionID, envProfile string) []string {
	var base []string

	// 1. Highest fidelity: live process environment profile (CLAUDE_CONFIG_DIR / CODEX_HOME / etc.)
	if envProfile != "" {
		base = liveryBaseForProfile(harness, envProfile)
	}

	// 2. Live foreground argv markers (e.g. --mcp-config=.../homes/claude/claude-gateway/... or codex company provider)
	if len(base) == 0 {
		for _, a := range fgArgv {
			marker := "/homes/" + harness + "/"
			if strings.Contains(a, marker) {
				if idx := strings.Index(a, marker); idx >= 0 {
					rest := a[idx+len(marker):]
					id := strings.SplitN(rest, "/", 2)[0]
					prof := strings.TrimPrefix(id, harness+"-")
					if b := liveryBaseForProfile(harness, prof); len(b) > 0 {
						base = b
						break
					}
				}
			}
			if harness == "codex" && strings.Contains(a, `model_provider="company"`) {
				base = liveryBaseForProfile("codex", "gateway")
				break
			}
		}
	}

	// 3. Terminal startup argv (`liv <harness> <profile>` or legacy shim `<harness>-<profile>`)
	if len(base) == 0 {
		for i := 0; i+2 < len(termArgv); i++ {
			if filepath.Base(termArgv[i]) == "liv" && launcher.NormalizeHarnessName(termArgv[i+1]) == harness {
				if b := liveryBaseForProfile(harness, termArgv[i+2]); len(b) > 0 {
					base = b
					break
				}
			}
		}
	}
	if len(base) == 0 {
		for _, tok := range termArgv {
			if strings.Contains(tok, "liv") {
				fields := strings.Fields(tok)
				for i := 0; i+2 < len(fields); i++ {
					if filepath.Base(fields[i]) == "liv" && launcher.NormalizeHarnessName(fields[i+1]) == harness {
						prof := strings.Trim(fields[i+2], `"' ;&|`)
						if b := liveryBaseForProfile(harness, prof); len(b) > 0 {
							base = b
							break
						}
					}
				}
				if len(base) > 0 {
					break
				}
			}
			if prof := extractLegacyShimProfile(harness, tok); prof != "" {
				base = liveryBaseForProfile(harness, prof)
				break
			}
		}
	}

	// 4. Fallback: launch via binary name directly (preserves direct non-gateway OAuth sessions)
	if len(base) == 0 {
		switch harness {
		case "codex":
			base = []string{"codex", "--no-daemon"}
		default:
			base = []string{launcher.DefaultBinaryForHarness(harness)}
		}
	}

	resolvedSession := strings.TrimSpace(sessionID)
	if resolvedSession == "" {
		resolvedSession = ExtractArgvSessionID(harness, fgArgv)
	}

	// Preserve key user flags from fgArgv (supporting both `--flag value` and `--flag=value`)
	var extra []string
	switch harness {
	case "claude":
		for i := 1; i < len(fgArgv); i++ {
			f, v, next, ok := splitFlagValue(fgArgv, i)
			switch f {
			case "--dangerously-skip-permissions":
				extra = append(extra, f)
			case "--permission-mode", "--model", "--effort", "--agent", "--add-dir":
				if ok && v != "" {
					extra = append(extra, f, v)
					if next {
						i++
					}
				}
			case "--resume", "-r", "--session-id":
				if next && ok && !strings.HasPrefix(v, "-") {
					i++
				}
			case "--continue", "-c":
				// Handled below so we never duplicate --continue alongside --resume <id>
			}
		}
		if resolvedSession != "" {
			extra = append(extra, "--resume", resolvedSession)
		} else {
			extra = append(extra, "--continue")
		}

	case "codex":
		for i := 1; i < len(fgArgv); i++ {
			f, v, next, ok := splitFlagValue(fgArgv, i)
			switch f {
			case "--dangerously-bypass-approvals-and-sandbox", "--full-auto", "--search":
				extra = append(extra, f)
			case "--model", "-m", "--sandbox", "-s", "--ask-for-approval", "-a", "--add-dir":
				if ok && v != "" {
					extra = append(extra, f, v)
					if next {
						i++
					}
				}
			case "-c", "--config":
				if ok && v != "" {
					if !isLiveryInjectedCodexConfig(v) {
						extra = append(extra, "-c", v)
					}
					if next {
						i++
					}
				}
			}
		}
		if resolvedSession != "" {
			extra = append(extra, "resume", resolvedSession)
		} else {
			extra = append(extra, "resume", "--last")
		}

	case "agy":
		for i := 1; i < len(fgArgv); i++ {
			f, v, next, ok := splitFlagValue(fgArgv, i)
			switch f {
			case "--dangerously-skip-permissions", "--sandbox":
				extra = append(extra, f)
			case "--mode", "--model", "--effort", "--agent", "--project", "--add-dir":
				if ok && v != "" {
					extra = append(extra, f, v)
					if next {
						i++
					}
				}
			case "--conversation", "--resume", "-r":
				if next && ok && !strings.HasPrefix(v, "-") {
					i++
				}
			case "--continue", "-c":
				// Handled below
			}
		}
		if resolvedSession != "" {
			extra = append(extra, "--resume", resolvedSession)
		} else {
			extra = append(extra, "--continue")
		}

	case "opencode":
		for i := 1; i < len(fgArgv); i++ {
			f, v, next, ok := splitFlagValue(fgArgv, i)
			switch f {
			case "--auto":
				extra = append(extra, f)
			case "--model", "-m":
				if ok && v != "" {
					extra = append(extra, f, v)
					if next {
						i++
					}
				}
			case "--session", "-s":
				if next && ok && !strings.HasPrefix(v, "-") {
					i++
				}
			case "--continue", "-c":
				// Handled below
			}
		}
		if resolvedSession != "" {
			extra = append(extra, "--session", resolvedSession)
		} else {
			extra = append(extra, "--continue")
		}
	}

	return append(base, extra...)
}

func formatArgvShell(argv []string) string {
	q := make([]string, 0, len(argv))
	for _, p := range argv {
		q = append(q, shellQuoteArg(p))
	}
	return strings.Join(q, " ")
}

// BuildResumeCommand constructs an in-place shell command that restarts the agent in the same CWD
// preserving its Livery profile (if used), permission/model flags, and resuming the conversation.
func BuildResumeCommand(harness string, termArgv, fgArgv []string, termCWD, fgCWD string) string {
	return BuildResumeCommandWithSession(harness, termArgv, fgArgv, termCWD, fgCWD, "")
}

// BuildResumeCommandWithSession builds the shell resume command using an explicit sessionID when known.
func BuildResumeCommandWithSession(harness string, termArgv, fgArgv []string, termCWD, fgCWD, sessionID string) string {
	return BuildResumeCommandWithProfile(harness, termArgv, fgArgv, termCWD, fgCWD, sessionID, "")
}

// BuildResumeCommandWithProfile builds the shell resume command using explicit sessionID and probed envProfile.
func BuildResumeCommandWithProfile(harness string, termArgv, fgArgv []string, termCWD, fgCWD, sessionID, envProfile string) string {
	cmd := formatArgvShell(BuildResumeArgvWithProfile(harness, termArgv, fgArgv, sessionID, envProfile))
	if fgCWD != "" && fgCWD != termCWD {
		cmd = "cd " + shellQuoteArg(fgCWD) + " && " + cmd
	}
	return cmd
}

// CheckRunningAgents inspects all live Herdr terminals across local + connected machines,
// detecting which running agents are executing outdated harness binaries.
func CheckRunningAgents(ctx context.Context, latest map[string]string) []RunningAgent {
	return CheckRunningAgentsWithOptions(ctx, latest, CheckAgentsOptions{IncludeResumeInfo: true})
}

// CheckRunningAgentsWithOptions inspects live Herdr terminals with configurable depth.
// Uses `hc connect` `events.subscribe` (~21ms from herdr-core's live push-synced snapshot).
// When UseProbeCache is enabled (default `liv agent ls`), serves per-machine binary/PID
// staleness immediately from `~/.cache/livery/agent-proc-cache.json` (~30ms total) and
// triggers OnStaleCache for async revalidation whenever cached data ages past CacheRefreshTTL
// or a newly spawned PID appears. Otherwise overlaps `events.subscribe` with speculative
// parallel per-machine `/proc` probes and saves fresh results back to the cache.
func CheckRunningAgentsWithOptions(ctx context.Context, latest map[string]string, opts CheckAgentsOptions) []RunningAgent {
	hcBin := findHCBinary()
	if hcBin == "" {
		return nil
	}

	type specJob struct {
		cancel context.CancelFunc
		done   chan machineProcProbe
		harns  map[string]bool
	}
	var hints map[string][]string
	var specJobs map[string]*specJob
	useCache := opts.UseProbeCache && !opts.IncludeResumeInfo

	if !useCache {
		// Launch speculative per-machine probes at T=0 in parallel with `events.subscribe`
		hints = loadAgentProbeHints()
		specJobs = make(map[string]*specJob, len(hints))
		for m, hs := range hints {
			sctx, scancel := context.WithCancel(ctx)
			ch := make(chan machineProcProbe, 1)
			hset := make(map[string]bool, len(hs))
			for _, h := range hs {
				hset[h] = true
			}
			specJobs[m] = &specJob{cancel: scancel, done: ch, harns: hset}
			go func(mach string, probeHarns []string, pctx context.Context, outCh chan<- machineProcProbe) {
				if mach == "" {
					outCh <- probeLocalSpeculative(pctx, probeHarns, opts.IncludeResumeInfo)
				} else {
					outCh <- probeRemoteSpeculative(pctx, hcBin, mach, probeHarns, opts.IncludeResumeInfo)
				}
			}(m, hs, sctx, ch)
		}
		defer func() {
			for _, j := range specJobs {
				j.cancel()
			}
		}()
	}

	terms, err := hcListTerminalsFull(ctx, hcBin)
	if err != nil {
		terms, err = hcListTerminalsFallback(ctx, hcBin)
		if err != nil {
			return nil
		}
	}

	type cand struct {
		term    *hcGetOut
		machine string
		harness string
	}
	var cands []cand
	pidsByMachine := map[string][]int{}
	harnessesByMachine := map[string][]string{}
	for _, g := range terms {
		if g == nil || g.State != "live" || g.Foreground == nil {
			continue
		}
		appName := ""
		if g.Status != nil {
			appName = g.Status.App
		}
		h := mapHerdrAgentToHarness(appName, g.Foreground.Name, g.Foreground.Argv)
		if h == "" {
			continue
		}
		machine := ""
		if m, _, ok := strings.Cut(g.Address, "/"); ok {
			machine = m
		}
		cands = append(cands, cand{term: g, machine: machine, harness: h})
		if g.Foreground.PID > 0 {
			pidsByMachine[machine] = append(pidsByMachine[machine], g.Foreground.PID)
		}
		harnessesByMachine[machine] = append(harnessesByMachine[machine], h)
	}
	if len(cands) == 0 {
		return nil
	}

	probes := map[string]machineProcProbe{}
	if useCache {
		cache := loadAgentProcCache()
		now := time.Now().Unix()
		ttlS := int64(15)
		if opts.CacheRefreshTTL > 0 {
			ttlS = int64(opts.CacheRefreshTTL.Seconds())
		}
		var uncachedMachines []string
		needsBgRefresh := false
		for m, pids := range pidsByMachine {
			entry, ok := cache.Machines[m]
			if !ok || len(entry.Probe.Bins) == 0 {
				uncachedMachines = append(uncachedMachines, m)
				continue
			}
			probes[m] = entry.Probe
			if now-entry.ProbedAt > ttlS {
				needsBgRefresh = true
			}
			if !needsBgRefresh {
				for _, p := range pids {
					if p > 0 {
						if _, found := entry.Probe.Procs[p]; !found {
							needsBgRefresh = true
							break
						}
					}
				}
			}
			if !needsBgRefresh {
				for _, h := range normalizeProbeHarnesses(harnessesByMachine[m]) {
					if _, found := entry.Probe.Bins[h]; !found {
						needsBgRefresh = true
						break
					}
				}
			}
		}
		// Cold start for any machine with zero cached entries: probe live once and save
		if len(uncachedMachines) > 0 {
			fresh := map[string]machineProcProbe{}
			var mu sync.Mutex
			var wg sync.WaitGroup
			for _, m := range uncachedMachines {
				wg.Add(1)
				go func(mach string) {
					defer wg.Done()
					pr := probeMachineProcs(ctx, hcBin, mach, pidsByMachine[mach], harnessesByMachine[mach], false)
					mu.Lock()
					probes[mach] = pr
					fresh[mach] = pr
					mu.Unlock()
				}(m)
			}
			wg.Wait()
			saveAgentProcCache(fresh)
			saveAgentProbeHints(loadAgentProbeHints(), harnessesByMachine)
		}
		if needsBgRefresh && opts.OnStaleCache != nil {
			opts.OnStaleCache()
		}
	} else {
		// Cancel speculative probes for any hinted machine that has no live agents right now
		for m, j := range specJobs {
			if len(pidsByMachine[m]) == 0 {
				j.cancel()
			}
		}

		var probeMu sync.Mutex
		var pwg sync.WaitGroup
		for m, pids := range pidsByMachine {
			pwg.Add(1)
			go func(mach string, ps []int, hs []string) {
				defer pwg.Done()
				pr := machineProcProbe{Bins: map[string]binMeta{}, Procs: map[int]procMeta{}}
				normHs := normalizeProbeHarnesses(hs)
				var missingPIDs []int
				var missingHarns []string
				if job, ok := specJobs[mach]; ok {
					pr = <-job.done
					for _, p := range ps {
						if p > 0 {
							if _, found := pr.Procs[p]; !found {
								missingPIDs = append(missingPIDs, p)
							}
						}
					}
					for _, h := range normHs {
						if !job.harns[h] {
							missingHarns = append(missingHarns, h)
						}
					}
				} else {
					missingPIDs = ps
					missingHarns = normHs
				}
				if len(missingPIDs) > 0 || len(missingHarns) > 0 {
					fbHarns := missingHarns
					if len(fbHarns) == 0 {
						if len(pr.Bins) == 0 {
							fbHarns = normHs
						} else {
							fbHarns = []string{} // skip re-probing binaries already resolved
						}
					}
					fb := probeMachineProcs(ctx, hcBin, mach, missingPIDs, fbHarns, opts.IncludeResumeInfo)
					mergeMachineProbe(&pr, fb)
				}
				probeMu.Lock()
				probes[mach] = pr
				probeMu.Unlock()
			}(m, pids, harnessesByMachine[m])
		}
		pwg.Wait()
		saveAgentProbeHints(hints, harnessesByMachine)
		saveAgentProcCache(probes)
	}

	scheduled := LoadScheduledRestarts()
	var agents []RunningAgent
	for _, c := range cands {
		g := c.term
		h := c.harness
		state := ""
		if g.Status != nil && g.Status.State != "" {
			state = g.Status.State
		}
		if state == "" {
			state = "idle"
		}
		pr := probes[c.machine]
		bm := pr.Bins[h]
		pm := pr.Procs[g.Foreground.PID]
		effArgv := g.Foreground.Argv
		if len(pm.Argv) > 0 {
			effArgv = pm.Argv
		}
		effPID := g.Foreground.PID
		if pm.RealPID > 0 {
			effPID = pm.RealPID
		}
		stale, runVer, reason := EvaluateAgentStaleness(h, g.Foreground.Name, pm, bm)
		where := ""
		if g.Labels != nil {
			where = g.Labels["where"]
		}
		cwd := g.Foreground.CWD
		if cwd == "" {
			cwd = g.CWD
		}
		sessID := ""
		resumeCmd := ""
		if opts.IncludeResumeInfo {
			sessID = pm.SessionID
			if sessID == "" {
				sessID = ExtractArgvSessionID(h, effArgv)
			}
			resumeCmd = BuildResumeCommandWithProfile(h, g.Argv, effArgv, g.CWD, cwd, sessID, pm.Profile)
		}
		ra := RunningAgent{
			Address:          g.Address,
			Machine:          c.machine,
			Where:            where,
			Title:            g.Title,
			Harness:          h,
			State:            state,
			PID:              effPID,
			CWD:              cwd,
			RunningExe:       pm.Exe,
			RunningVersion:   runVer,
			InstalledVersion: bm.Version,
			LatestVersion:    latest[h],
			Stale:            stale,
			Reason:           reason,
			SessionID:        sessID,
			ResumeCmd:        resumeCmd,
			Scheduled:        scheduled[g.Address],
		}
		agents = append(agents, ra)
	}

	sort.Slice(agents, func(i, j int) bool {
		if agents[i].Stale != agents[j].Stale {
			return agents[i].Stale
		}
		if agents[i].Machine != agents[j].Machine {
			return agents[i].Machine < agents[j].Machine
		}
		return agents[i].Where < agents[j].Where
	})
	return agents
}

type RestartOptions struct {
	Force        bool
	PollInterval time.Duration
	Timeout      time.Duration
}

var bgShellOnlyStatusRe = regexp.MustCompile(`(?i)^\d+\s+shells?\s+still\s+running$`)

// isAgentIdleForRestart returns true when the harness has finished its active turn.
// Claude Code with a lingering background shell (e.g. `hyp wait`) reports state="working",
// msg="1 shell still running" even while sitting idle at `❯`; we confirm no active spinner
// ("esc to interrupt") appears on screen before treating it as idle.
func isAgentIdleForRestart(ctx context.Context, hcBin, addr string, cur *hcGetOut) (bool, string) {
	st := "idle"
	msg := ""
	if cur != nil && cur.Status != nil {
		if cur.Status.State != "" {
			st = cur.Status.State
		}
		msg = strings.TrimSpace(cur.Status.Msg)
	}
	if st == "idle" || st == "done" {
		return true, st
	}
	if st == "working" && bgShellOnlyStatusRe.MatchString(msg) {
		if out, err := exec.CommandContext(ctx, hcBin, "read", addr, "--lines", "10").Output(); err == nil {
			clean := strings.ToLower(stripANSI(string(out)))
			if !strings.Contains(clean, "esc to interrupt") {
				return true, "idle (bg shell)"
			}
		}
	}
	return false, st
}

// RestartAgent waits until the Herdr agent at addr is idle/done (unless opts.Force is true),
// gracefully exits the old harness process back to its terminal shell, and relaunches it
// in-place with the resumed conversation on the newly installed binary.
func RestartAgent(ctx context.Context, addr string, opts RestartOptions) (*ScheduledRestart, error) {
	hcBin := findHCBinary()
	if hcBin == "" {
		return nil, fmt.Errorf("hc binary not found on PATH")
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = 3 * time.Second
	}
	if opts.Timeout <= 0 {
		opts.Timeout = 30 * time.Minute
	}
	mode := "wait-idle"
	if opts.Force {
		mode = "force"
	}

	g, err := hcGetTerminal(ctx, hcBin, addr)
	if err != nil {
		return nil, fmt.Errorf("hc get %s: %w", addr, err)
	}
	if g.State != "live" || g.Foreground == nil {
		return nil, fmt.Errorf("%s is not running a live agent", addr)
	}
	appName := ""
	if g.Status != nil {
		appName = g.Status.App
	}
	harness := mapHerdrAgentToHarness(appName, g.Foreground.Name, g.Foreground.Argv)
	if harness == "" {
		return nil, fmt.Errorf("%s foreground (%s) is not a recognized harness", addr, g.Foreground.Name)
	}
	where := ""
	if g.Labels != nil {
		where = g.Labels["where"]
	}
	cwd := g.Foreground.CWD
	if cwd == "" {
		cwd = g.CWD
	}
	machine, _, isRemote := strings.Cut(addr, "/")
	if !isRemote {
		machine = ""
	}
	preSessID := ""
	envProfile := ""
	effFGArgv := g.Foreground.Argv
	if g.Foreground.PID > 0 {
		pr := probeMachineProcs(ctx, hcBin, machine, []int{g.Foreground.PID}, []string{harness}, true)
		pm := pr.Procs[g.Foreground.PID]
		if len(pm.Argv) > 0 {
			effFGArgv = pm.Argv
		}
		envProfile = pm.Profile
		preSessID = pm.SessionID
	}
	if preSessID == "" {
		preSessID = ExtractArgvSessionID(harness, effFGArgv)
	}
	resumeCmd := BuildResumeCommandWithProfile(harness, g.Argv, effFGArgv, g.CWD, cwd, preSessID, envProfile)

	sr := &ScheduledRestart{
		Address:   addr,
		Harness:   harness,
		Where:     where,
		Mode:      mode,
		Status:    "waiting_idle",
		WorkerPID: os.Getpid(),
		SessionID: preSessID,
		ResumeCmd: resumeCmd,
		Message:   "checking agent state",
	}
	_ = UpsertScheduledRestart(sr)

	// Phase 1: Wait until idle/done unless Force
	deadline := time.Now().Add(opts.Timeout)
	for {
		cur, err := hcGetTerminal(ctx, hcBin, addr)
		if err != nil || cur.State != "live" || cur.Foreground == nil {
			sr.Status = "failed"
			sr.Message = "terminal exited before restart"
			_ = UpsertScheduledRestart(sr)
			return sr, fmt.Errorf("%s: terminal no longer live", addr)
		}
		idleNow, st := isAgentIdleForRestart(ctx, hcBin, addr, cur)
		if opts.Force || idleNow {
			g = cur
			break
		}
		if time.Now().After(deadline) {
			sr.Status = "failed"
			sr.Message = fmt.Sprintf("timed out waiting for idle (still %s)", st)
			_ = UpsertScheduledRestart(sr)
			return sr, fmt.Errorf("%s: timed out waiting for idle", addr)
		}
		sr.Status = "waiting_idle"
		sr.Message = fmt.Sprintf("waiting for idle (currently %s)", st)
		_ = UpsertScheduledRestart(sr)

		select {
		case <-ctx.Done():
			sr.Status = "canceled"
			sr.Message = "canceled"
			_ = UpsertScheduledRestart(sr)
			return sr, ctx.Err()
		case <-time.After(opts.PollInterval):
		}
	}

	// Refresh CWD, real child argv, env profile, and pre-exit per-PID session ID right before exiting
	if g.Foreground.CWD != "" {
		cwd = g.Foreground.CWD
	}
	oldPID := g.Foreground.PID
	killPID := oldPID
	effFGArgv = g.Foreground.Argv
	if oldPID > 0 {
		pr := probeMachineProcs(ctx, hcBin, machine, []int{oldPID}, []string{harness}, true)
		pm := pr.Procs[oldPID]
		if pm.RealPID > 0 {
			killPID = pm.RealPID
		}
		if len(pm.Argv) > 0 {
			effFGArgv = pm.Argv
		}
		if pm.Profile != "" {
			envProfile = pm.Profile
		}
		if pm.SessionID != "" {
			preSessID = pm.SessionID
		}
	}
	if preSessID == "" {
		preSessID = ExtractArgvSessionID(harness, effFGArgv)
	}

	// Phase 2: Gracefully exit old harness so it flushes state & prints its resume banner
	sr.Status = "restarting"
	sr.SessionID = preSessID
	sr.Message = "exiting old harness process"
	_ = UpsertScheduledRestart(sr)

	curState := ""
	if g.Status != nil {
		curState = g.Status.State
	}
	if opts.Force && (curState == "working" || curState == "blocked") {
		_ = exec.CommandContext(ctx, hcBin, "interrupt", addr).Run()
		time.Sleep(1500 * time.Millisecond)
	}

	switch harness {
	case "claude", "agy":
		_ = exec.CommandContext(ctx, hcBin, "send", addr, "/exit").Run()
	case "codex":
		// Codex prompts "press Ctrl-C again to quit"; send two gentle Ctrl-Cs so it exits cleanly and prints `codex resume <uuid>`
		_ = exec.CommandContext(ctx, hcBin, "keys", addr, "ctrl+c").Run()
		time.Sleep(350 * time.Millisecond)
		_ = exec.CommandContext(ctx, hcBin, "keys", addr, "ctrl+c").Run()
	case "opencode":
		_ = exec.CommandContext(ctx, hcBin, "keys", addr, "ctrl+c").Run()
	}

	droppedToShell := false
	terminalFinished := false
	shellPID := 0
	for attempt := 0; attempt < 24; attempt++ {
		time.Sleep(450 * time.Millisecond)
		cur, err := hcGetTerminal(ctx, hcBin, addr)
		if err != nil {
			sr.Status = "failed"
			sr.Message = "terminal vanished when exiting " + harness
			_ = UpsertScheduledRestart(sr)
			return sr, fmt.Errorf("%s vanished when exiting %s", addr, harness)
		}
		if cur.State != "live" {
			// Direct PID-1 terminal (no wrapping interactive shell): finished cleanly; we will read its banner & respawn it with resume!
			terminalFinished = true
			break
		}
		if cur.Foreground == nil || cur.Foreground.PID != oldPID {
			droppedToShell = true
			if cur.Foreground != nil {
				shellPID = cur.Foreground.PID
			}
			break
		}
		// If oldPID was a non-interactive shell wrapper (sh -c "liv ...; exec $SHELL -l"),
		// exiting the child harness lets `exec` replace sh in-place with the SAME PID!
		if killPID != oldPID && (cur.Status == nil || cur.Status.App == "") {
			droppedToShell = true
			shellPID = cur.Foreground.PID
			break
		}
		// Escalate exit keystrokes gently if initial exit didn't close the TUI
		if attempt == 4 {
			switch harness {
			case "agy":
				_ = exec.CommandContext(ctx, hcBin, "keys", addr, "ctrl+d", "ctrl+d").Run()
			case "claude":
				_ = exec.CommandContext(ctx, hcBin, "keys", addr, "ctrl+c", "ctrl+c").Run()
			case "codex":
				_ = exec.CommandContext(ctx, hcBin, "keys", addr, "ctrl+d").Run()
			default:
				_ = exec.CommandContext(ctx, hcBin, "keys", addr, "ctrl+d").Run()
			}
		} else if attempt == 12 && opts.Force && killPID > 0 {
			if isRemote {
				_ = exec.CommandContext(ctx, hcBin, "exec", "--on", machine, "--", "kill", "-TERM", strconv.Itoa(killPID)).Run()
			} else {
				_ = syscall.Kill(killPID, syscall.SIGTERM)
			}
		}
	}
	if !droppedToShell && !terminalFinished {
		sr.Status = "failed"
		sr.Message = fmt.Sprintf("old %s (pid %d) did not exit", harness, oldPID)
		_ = UpsertScheduledRestart(sr)
		return sr, fmt.Errorf("%s: old %s (pid %d) did not exit", addr, harness, oldPID)
	}

	// Phase 2.5: Read exit banner from terminal output to capture exact session/conversation UUID
	time.Sleep(350 * time.Millisecond)
	finalSessID := preSessID
	if readOut, err := exec.CommandContext(ctx, hcBin, "read", addr, "--lines", "40").Output(); err == nil {
		if bannerID := ParseExitBannerSessionID(harness, string(readOut)); bannerID != "" {
			finalSessID = bannerID
		}
	}
	resumeArgv := BuildResumeArgvWithProfile(harness, g.Argv, effFGArgv, finalSessID, envProfile)
	resumeCmd = BuildResumeCommandWithProfile(harness, g.Argv, effFGArgv, g.CWD, cwd, finalSessID, envProfile)
	sr.SessionID = finalSessID
	sr.ResumeCmd = resumeCmd

	resumeTag := "last"
	if finalSessID != "" {
		if len(finalSessID) > 8 {
			resumeTag = finalSessID[:8]
		} else {
			resumeTag = finalSessID
		}
	}

	// Phase 3: Relaunch with updated binary & resumed conversation
	sr.Message = fmt.Sprintf("relaunching on updated %s (resume %s)", harness, resumeTag)
	_ = UpsertScheduledRestart(sr)

	if droppedToShell {
		time.Sleep(300 * time.Millisecond)
		if err := exec.CommandContext(ctx, hcBin, "send", addr, resumeCmd).Run(); err != nil {
			sr.Status = "failed"
			sr.Message = "failed to send resume command: " + err.Error()
			_ = UpsertScheduledRestart(sr)
			return sr, err
		}

		// Confirm new agent process spawned
		for i := 0; i < 8; i++ {
			time.Sleep(500 * time.Millisecond)
			if cur, err := hcGetTerminal(ctx, hcBin, addr); err == nil && cur.Foreground != nil && cur.Foreground.PID != shellPID && cur.Foreground.PID != oldPID {
				break
			}
		}

		sr.Status = "done"
		sr.Message = fmt.Sprintf("restarted on updated %s (resumed %s)", harness, resumeTag)
		_ = UpsertScheduledRestart(sr)
		InvalidateAgentProcPID(machine, oldPID)
		return sr, nil
	}

	// Direct PID-1 terminal finished cleanly -> respawn wrapped in a persistent interactive shell so future restarts happen in-place!
	newAddr, err := respawnFinishedTerminal(ctx, hcBin, addr, machine, g, cwd, resumeArgv)
	if err != nil {
		sr.Status = "failed"
		sr.Message = "failed to respawn resumed terminal: " + err.Error()
		_ = UpsertScheduledRestart(sr)
		return sr, err
	}
	sr.NewAddress = newAddr
	sr.Status = "done"
	if newAddr != "" {
		sr.Message = fmt.Sprintf("restarted as %s on updated %s (resumed %s)", newAddr, harness, resumeTag)
	} else {
		sr.Message = fmt.Sprintf("restarted in new tab on updated %s (resumed %s)", harness, resumeTag)
	}
	_ = UpsertScheduledRestart(sr)
	InvalidateAgentProcPID(machine, oldPID)
	return sr, nil
}

func findHerdrAppBinary() string {
	if p, err := exec.LookPath("herdr-app"); err == nil {
		return p
	}
	home, _ := os.UserHomeDir()
	for _, c := range []string{
		filepath.Join(home, ".local", "bin", "herdr-app"),
		"/opt/homebrew/bin/herdr-app",
		"/usr/local/bin/herdr-app",
	} {
		if st, err := os.Stat(c); err == nil && !st.IsDir() && st.Mode().Perm()&0o111 != 0 {
			return c
		}
	}
	return ""
}

func respawnFinishedTerminal(ctx context.Context, hcBin, oldAddr, machine string, g *hcGetOut, cwd string, resumeArgv []string) (string, error) {
	// If the finished terminal belonged to a Herdr UI space and herdr-app is available, reopen it as a tab in the same space
	// (herdr-app tab.new automatically wraps argv in an interactive login shell so future restarts happen in-place).
	if spaceID := strings.TrimSpace(g.Labels["herdr.space"]); spaceID != "" {
		if appBin := findHerdrAppBinary(); appBin != "" {
			argvJSON, _ := json.Marshal(resumeArgv)
			args := []string{"do", "tab.new", "--space", spaceID, "--argv", string(argvJSON), "--focus", "false"}
			if cwd != "" {
				args = append(args, "--folder", cwd)
			}
			if g.Name != "" {
				args = append(args, "--name", g.Name)
			}
			if err := exec.CommandContext(ctx, appBin, args...).Run(); err == nil {
				_ = exec.CommandContext(ctx, hcBin, "rm", oldAddr).Run()
				return "", nil
			}
		}
	}

	// Background / sub-agent terminal (or headless controller): respawn via `hc run --bg --keep` wrapped in an interactive shell.
	runArgs := []string{"run", "--bg", "--keep", "--json"}
	if machine != "" {
		runArgs = append(runArgs, "--on", machine)
	}
	if cwd != "" {
		runArgs = append(runArgs, "--cwd", cwd)
	}
	if g.Parent != "" {
		parent := g.Parent
		if machine != "" && strings.HasPrefix(parent, machine+"/") {
			parent = strings.TrimPrefix(parent, machine+"/")
		}
		runArgs = append(runArgs, "--parent", parent)
	} else {
		runArgs = append(runArgs, "--no-parent")
	}
	if !g.DieWithParent {
		runArgs = append(runArgs, "--outlive-parent")
	}
	if !g.Notify {
		runArgs = append(runArgs, "--no-notify")
	}
	if g.Name != "" {
		runArgs = append(runArgs, "--name", g.Name)
	}
	var labelKeys []string
	for k := range g.Labels {
		if k == "herdr.seen" || k == "herdr.tab" || k == "herdr.space" {
			continue
		}
		labelKeys = append(labelKeys, k)
	}
	sort.Strings(labelKeys)
	for _, k := range labelKeys {
		runArgs = append(runArgs, "--label", k+"="+g.Labels[k])
	}

	// Wrap in an interactive login shell (`-lic`, matching herdr-app's tab wrapper) so job control
	// gives the harness its own foreground process group (`TPGID == harness.PID`) and exiting drops
	// cleanly into an interactive shell for future in-place restarts.
	wrapper := `shell=${SHELL:-/bin/sh}
case "${shell##*/}" in
  fish) exec "$shell" -lic 'command $argv[2..]; exec $argv[1] -li' "$shell" "$@" ;;
  sh|bash|zsh|dash|ksh) exec "$shell" -lic '"$@"; exec "$0" -li' "$shell" "$@" ;;
  *) exec sh -ic '"$@"; exec "${SHELL:-sh}" -i' sh "$@" ;;
esac`
	runArgs = append(runArgs, "--", "sh", "-c", wrapper, "sh")
	runArgs = append(runArgs, resumeArgv...)

	out, err := exec.CommandContext(ctx, hcBin, runArgs...).Output()
	if err != nil {
		return "", fmt.Errorf("hc run respawn failed: %w", err)
	}
	var spawned struct {
		Address string `json:"address"`
	}
	_ = json.Unmarshal(out, &spawned)
	_ = exec.CommandContext(ctx, hcBin, "rm", oldAddr).Run()
	return spawned.Address, nil
}

// SpawnDetachedRestart launches `liv agent restart --worker ...` in a detached session so
// idle-waiting survives CLI/Herdr exec completion and updates restarts.json live.
func SpawnDetachedRestart(addr string, opts RestartOptions) (*ScheduledRestart, error) {
	// Cancel any existing watcher for this address first
	CancelScheduledRestart(addr)

	exe, err := os.Executable()
	if err != nil {
		exe = "liv"
	}
	args := []string{"agent", "restart", "--worker", "--poll", opts.PollInterval.String(), "--timeout", opts.Timeout.String()}
	if opts.Force {
		args = append(args, "--force")
	}
	args = append(args, addr)

	logDir := filepath.Dir(restartsStatePath())
	_ = os.MkdirAll(logDir, 0o755)
	safeAddr := strings.ReplaceAll(addr, "/", "_")
	logFile, _ := os.OpenFile(filepath.Join(logDir, "restart-"+safeAddr+".log"), os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)

	cmd := exec.Command(exe, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if logFile != nil {
		cmd.Stdout = logFile
		cmd.Stderr = logFile
	}
	if err := cmd.Start(); err != nil {
		if logFile != nil {
			logFile.Close()
		}
		return nil, err
	}
	pid := cmd.Process.Pid
	_ = cmd.Process.Release()
	if logFile != nil {
		logFile.Close()
	}

	mode := "wait-idle"
	status := "waiting_idle"
	msg := "waiting for idle…"
	if opts.Force {
		mode = "force"
		status = "restarting"
		msg = "force restarting…"
	}
	sr := &ScheduledRestart{
		Address:   addr,
		Mode:      mode,
		Status:    status,
		WorkerPID: pid,
		Message:   msg,
	}
	_ = UpsertScheduledRestart(sr)
	return sr, nil
}
