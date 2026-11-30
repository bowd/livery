package fleet

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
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
	ResumeCmd        string            `json:"resume_cmd,omitempty"`
	Scheduled        *ScheduledRestart `json:"scheduled,omitempty"`
}

type ScheduledRestart struct {
	Address     string `json:"address"`
	Harness     string `json:"harness,omitempty"`
	Where       string `json:"where,omitempty"`
	Mode        string `json:"mode"`   // wait-idle | force
	Status      string `json:"status"` // waiting_idle | restarting | done | failed | canceled
	WorkerPID   int    `json:"worker_pid,omitempty"`
	ScheduledAt string `json:"scheduled_at"`
	UpdatedAt   string `json:"updated_at"`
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
	Address    string            `json:"address"`
	Argv       []string          `json:"argv"`
	CWD        string            `json:"cwd"`
	State      string            `json:"state"`
	Title      string            `json:"title"`
	Labels     map[string]string `json:"labels"`
	Foreground *struct {
		Argv []string `json:"argv"`
		CWD  string   `json:"cwd"`
		Name string   `json:"name"`
		PID  int      `json:"pid"`
	} `json:"foreground"`
	Status *struct {
		App   string `json:"app"`
		State string `json:"state"`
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
	Exe   string
	AgeS  int64
	Start int64
}

func probeMachineProcs(ctx context.Context, hcBin, machine string, pids []int) machineProcProbe {
	res := machineProcProbe{
		Bins:  map[string]binMeta{},
		Procs: map[int]procMeta{},
	}
	var pidStrs []string
	for _, p := range pids {
		if p > 0 {
			pidStrs = append(pidStrs, strconv.Itoa(p))
		}
	}
	pidList := strings.Join(pidStrs, " ")
	pidCSV := strings.Join(pidStrs, ",")

	script := fmt.Sprintf(`set -u
export PATH="$HOME/.local/bin:$HOME/.opencode/bin:$HOME/.claude/local:$HOME/.codex/packages/standalone/current/bin:/opt/homebrew/bin:/usr/local/bin:$PATH"
OS=$(uname -s | tr '[:upper:]' '[:lower:]')
NOW=$(date +%%s)
printf 'NOW=%%s\n' "$NOW"
find_real() {
  n="$1"
  IFS=:
  for d in $PATH; do
    [ -n "$d" ] || continue
    p="$d/$n"
    if [ -f "$p" ] && [ -x "$p" ]; then
      if ! head -c 256 "$p" 2>/dev/null | grep -q "Managed by agent-config launcher"; then
        printf '%%s\n' "$p"
        unset IFS
        return 0
      fi
    fi
  done
  unset IFS
  return 1
}
resolve_link() {
  p="$1"
  readlink -f "$p" 2>/dev/null || python3 -c 'import os,sys; print(os.path.realpath(sys.argv[1]))' "$p" 2>/dev/null || printf '%%s\n' "$p"
}
file_mtime() {
  p="$1"
  if [ "$OS" = "darwin" ]; then
    stat -L -f '%%m' "$p" 2>/dev/null || echo 0
  else
    stat -L -c '%%Y' "$p" 2>/dev/null || echo 0
  fi
}
for h in claude codex agy opencode; do
  if B=$(find_real "$h"); then
    R=$(resolve_link "$B")
    M=$(file_mtime "$B")
    V=$("$B" --version 2>&1 | head -n 1 || true)
    printf 'BIN|%%s|%%s|%%s|%%s|%%s\n' "$h" "$B" "$R" "$M" "$V"
  fi
done
if [ -n %q ]; then
  if [ "$OS" = "linux" ]; then
    for pid in %s; do
      exe=$(readlink "/proc/$pid/exe" 2>/dev/null || true)
      age=$(ps -o etimes= -p "$pid" 2>/dev/null | tr -d ' ' || echo 0)
      printf 'PROC|%%s|%%s|%%s\n' "$pid" "$age" "$exe"
    done
  else
    # macOS: batch lsof for txt paths + ps elapsed time
    for pid in %s; do
      et=$(ps -o etime= -p "$pid" 2>/dev/null | tr -d ' ' || true)
      exe=$(lsof -a -p "$pid" -d txt -Fn 2>/dev/null | awk '/^n/ { p=substr($0,2); if (p ~ /(claude|codex|agy|opencode)/ && p !~ /\.(dylib|so|node|sqlite|db|lock)/) { print p; exit } }' || true)
      printf 'PROCMAC|%%s|%%s|%%s\n' "$pid" "$et" "$exe"
    done
  fi
fi
`, pidCSV, pidList, pidList)

	var cmd *exec.Cmd
	if machine == "" {
		cmd = exec.CommandContext(ctx, "sh", "-s")
		cmd.Stdin = strings.NewReader(script)
	} else {
		cmd = exec.CommandContext(ctx, hcBin, "exec", "--on", machine, "-i", "--", "sh", "-s")
		cmd.Stdin = strings.NewReader(script)
	}
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return res
	}
	nowEpoch := time.Now().Unix()
	for _, ln := range strings.Split(stdout.String(), "\n") {
		ln = strings.TrimSpace(ln)
		if strings.HasPrefix(ln, "NOW=") {
			if n, err := strconv.ParseInt(strings.TrimPrefix(ln, "NOW="), 10, 64); err == nil && n > 0 {
				nowEpoch = n
			}
			continue
		}
		if strings.HasPrefix(ln, "BIN|") {
			parts := strings.SplitN(ln, "|", 6)
			if len(parts) == 6 {
				mt, _ := strconv.ParseInt(parts[4], 10, 64)
				res.Bins[parts[1]] = binMeta{
					Path:    parts[2],
					Real:    parts[3],
					Mtime:   mt,
					Version: ExtractSemver(parts[5]),
				}
			}
			continue
		}
		if strings.HasPrefix(ln, "PROC|") {
			parts := strings.SplitN(ln, "|", 4)
			if len(parts) == 4 {
				pid, _ := strconv.Atoi(parts[1])
				age, _ := strconv.ParseInt(parts[2], 10, 64)
				res.Procs[pid] = procMeta{Exe: parts[3], AgeS: age, Start: nowEpoch - age}
			}
			continue
		}
		if strings.HasPrefix(ln, "PROCMAC|") {
			parts := strings.SplitN(ln, "|", 4)
			if len(parts) == 4 {
				pid, _ := strconv.Atoi(parts[1])
				age := parsePSEtime(parts[2])
				res.Procs[pid] = procMeta{Exe: parts[3], AgeS: age, Start: nowEpoch - age}
			}
		}
	}
	return res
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

// BuildResumeCommand constructs an in-place shell command that restarts the agent in the same CWD
// preserving its Livery profile (if used), permission/model flags, and resuming the conversation.
func BuildResumeCommand(harness string, termArgv, fgArgv []string, termCWD, fgCWD string) string {
	var base []string

	// 1. Check if terminal originally started via `liv <harness> <profile>`
	for i := 0; i+2 < len(termArgv); i++ {
		if filepath.Base(termArgv[i]) == "liv" && launcher.NormalizeHarnessName(termArgv[i+1]) == harness {
			base = []string{"liv", harness, termArgv[i+2]}
			if harness == "codex" {
				base = append(base, "--no-daemon")
			}
			break
		}
	}
	// 2. Otherwise inspect fgArgv for Livery shadow home markers (e.g. homes/claude/claude-gateway)
	if len(base) == 0 {
		for _, a := range fgArgv {
			if harness == "claude" && strings.Contains(a, "/homes/claude/") {
				if idx := strings.Index(a, "/homes/claude/"); idx >= 0 {
					rest := a[idx+len("/homes/claude/"):]
					id := strings.SplitN(rest, "/", 2)[0]
					prof := strings.TrimPrefix(id, "claude-")
					if prof != "" {
						base = []string{"liv", "claude", prof}
						break
					}
				}
			}
			if harness == "codex" && strings.Contains(a, `model_provider="company"`) {
				base = []string{"liv", "codex", "gateway", "--no-daemon"}
				break
			}
		}
	}
	// 3. Fallback: launch via binary name directly (preserves direct non-gateway OAuth sessions)
	if len(base) == 0 {
		switch harness {
		case "codex":
			base = []string{"codex", "--no-daemon"}
		default:
			base = []string{launcher.DefaultBinaryForHarness(harness)}
		}
	}

	// Preserve key user flags & explicit session resume IDs from fgArgv
	var extra []string
	hasResume := false
	switch harness {
	case "claude":
		for i := 1; i < len(fgArgv); i++ {
			a := fgArgv[i]
			switch a {
			case "--dangerously-skip-permissions":
				extra = append(extra, a)
			case "--permission-mode", "--model":
				if i+1 < len(fgArgv) {
					extra = append(extra, a, fgArgv[i+1])
					i++
				}
			case "--resume", "-r":
				if i+1 < len(fgArgv) && !strings.HasPrefix(fgArgv[i+1], "-") {
					extra = append(extra, "--resume", fgArgv[i+1])
					hasResume = true
					i++
				}
			case "--continue", "-c":
				extra = append(extra, "--continue")
				hasResume = true
			}
		}
		if !hasResume {
			extra = append(extra, "--continue")
		}

	case "codex":
		var resumeSub []string
		for i := 1; i < len(fgArgv); i++ {
			a := fgArgv[i]
			switch a {
			case "--dangerously-bypass-approvals-and-sandbox", "--full-auto":
				extra = append(extra, a)
			case "--model", "-m":
				if i+1 < len(fgArgv) {
					extra = append(extra, a, fgArgv[i+1])
					i++
				}
			case "resume":
				if i+1 < len(fgArgv) {
					resumeSub = []string{"resume", fgArgv[i+1]}
					hasResume = true
					i++
				}
			}
		}
		if hasResume {
			extra = append(extra, resumeSub...)
		} else {
			extra = append(extra, "resume", "--last")
		}

	case "agy":
		for i := 1; i < len(fgArgv); i++ {
			a := fgArgv[i]
			switch a {
			case "--dangerously-skip-permissions", "--sandbox":
				extra = append(extra, a)
			case "--mode", "--model", "--effort", "--agent", "--project":
				if i+1 < len(fgArgv) {
					extra = append(extra, a, fgArgv[i+1])
					i++
				}
			case "--conversation", "--resume", "-r":
				if i+1 < len(fgArgv) && !strings.HasPrefix(fgArgv[i+1], "-") {
					extra = append(extra, "--resume", fgArgv[i+1])
					hasResume = true
					i++
				}
			case "--continue", "-c":
				extra = append(extra, "--continue")
				hasResume = true
			}
		}
		if !hasResume {
			extra = append(extra, "--continue")
		}

	case "opencode":
		extra = append(extra, "--continue")
	}

	parts := append(base, extra...)
	var q []string
	for _, p := range parts {
		q = append(q, shellQuoteArg(p))
	}
	cmd := strings.Join(q, " ")
	if fgCWD != "" && fgCWD != termCWD {
		cmd = "cd " + shellQuoteArg(fgCWD) + " && " + cmd
	}
	return cmd
}

// CheckRunningAgents inspects all live Herdr terminals across local + connected machines,
// detecting which running agents are executing outdated harness binaries.
func CheckRunningAgents(ctx context.Context, latest map[string]string) []RunningAgent {
	hcBin := findHCBinary()
	if hcBin == "" {
		return nil
	}
	out, err := exec.CommandContext(ctx, hcBin, "ls", "--json").Output()
	if err != nil {
		return nil
	}
	var list hcListOut
	if err := json.Unmarshal(out, &list); err != nil {
		return nil
	}

	type cand struct {
		addr    string
		machine string
		agent   string
		status  string
		where   string
		cwd     string
	}
	var cands []cand
	for _, t := range list.Terminals {
		if t.State != "live" {
			continue
		}
		h := mapHerdrAgentToHarness(t.Agent, "", nil)
		if h == "" {
			continue
		}
		machine := ""
		if m, _, ok := strings.Cut(t.Address, "/"); ok {
			machine = m
		}
		cands = append(cands, cand{
			addr: t.Address, machine: machine, agent: h, status: t.Status, where: t.Where, cwd: t.CWD,
		})
	}
	if len(cands) == 0 {
		return nil
	}

	// Fetch `hc get <addr> --json` concurrently
	details := make([]*hcGetOut, len(cands))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 8)
	for i, c := range cands {
		wg.Add(1)
		go func(idx int, addr string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			g, _ := hcGetTerminal(ctx, hcBin, addr)
			details[idx] = g
		}(i, c.addr)
	}
	wg.Wait()

	// Group PIDs per machine for one batch probe per machine
	pidsByMachine := map[string][]int{}
	for i, c := range cands {
		if g := details[i]; g != nil && g.Foreground != nil && g.Foreground.PID > 0 {
			pidsByMachine[c.machine] = append(pidsByMachine[c.machine], g.Foreground.PID)
		}
	}
	probes := map[string]machineProcProbe{}
	var probeMu sync.Mutex
	var pwg sync.WaitGroup
	for m, pids := range pidsByMachine {
		pwg.Add(1)
		go func(mach string, ps []int) {
			defer pwg.Done()
			pr := probeMachineProcs(ctx, hcBin, mach, ps)
			probeMu.Lock()
			probes[mach] = pr
			probeMu.Unlock()
		}(m, pids)
	}
	pwg.Wait()

	scheduled := LoadScheduledRestarts()
	var agents []RunningAgent
	for i, c := range cands {
		g := details[i]
		if g == nil || g.Foreground == nil {
			continue
		}
		h := mapHerdrAgentToHarness(c.agent, g.Foreground.Name, g.Foreground.Argv)
		if h == "" {
			h = c.agent
		}
		state := c.status
		if g.Status != nil && g.Status.State != "" {
			state = g.Status.State
		}
		if state == "" {
			state = "idle"
		}
		pr := probes[c.machine]
		bm := pr.Bins[h]
		pm := pr.Procs[g.Foreground.PID]
		stale, runVer, reason := EvaluateAgentStaleness(h, g.Foreground.Name, pm, bm)
		where := c.where
		if where == "" && g.Labels != nil {
			where = g.Labels["where"]
		}
		cwd := g.Foreground.CWD
		if cwd == "" {
			cwd = g.CWD
		}
		resumeCmd := BuildResumeCommand(h, g.Argv, g.Foreground.Argv, g.CWD, cwd)
		ra := RunningAgent{
			Address:          c.addr,
			Machine:          c.machine,
			Where:            where,
			Title:            g.Title,
			Harness:          h,
			State:            state,
			PID:              g.Foreground.PID,
			CWD:              cwd,
			RunningExe:       pm.Exe,
			RunningVersion:   runVer,
			InstalledVersion: bm.Version,
			LatestVersion:    latest[h],
			Stale:            stale,
			Reason:           reason,
			ResumeCmd:        resumeCmd,
			Scheduled:        scheduled[c.addr],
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
	resumeCmd := BuildResumeCommand(harness, g.Argv, g.Foreground.Argv, g.CWD, cwd)

	sr := &ScheduledRestart{
		Address:   addr,
		Harness:   harness,
		Where:     where,
		Mode:      mode,
		Status:    "waiting_idle",
		WorkerPID: os.Getpid(),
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
		st := "idle"
		if cur.Status != nil && cur.Status.State != "" {
			st = cur.Status.State
		}
		if opts.Force || st == "idle" || st == "done" {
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

	// Phase 2: Gracefully exit old harness back to shell
	sr.Status = "restarting"
	sr.Message = "exiting old harness process"
	_ = UpsertScheduledRestart(sr)

	oldPID := g.Foreground.PID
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
	case "codex", "opencode":
		_ = exec.CommandContext(ctx, hcBin, "keys", addr, "ctrl+c").Run()
	}

	droppedToShell := false
	shellPID := 0
	for attempt := 0; attempt < 22; attempt++ {
		time.Sleep(450 * time.Millisecond)
		cur, err := hcGetTerminal(ctx, hcBin, addr)
		if err != nil || cur.State != "live" {
			sr.Status = "failed"
			sr.Message = "terminal closed instead of returning to shell"
			_ = UpsertScheduledRestart(sr)
			return sr, fmt.Errorf("%s closed when exiting %s", addr, harness)
		}
		if cur.Foreground == nil || cur.Foreground.PID != oldPID {
			droppedToShell = true
			if cur.Foreground != nil {
				shellPID = cur.Foreground.PID
			}
			break
		}
		// Escalate exit keystrokes gently if /exit or first ctrl+c didn't close the TUI
		if attempt == 4 {
			if harness == "agy" {
				_ = exec.CommandContext(ctx, hcBin, "keys", addr, "ctrl+d", "ctrl+d").Run()
			} else if harness == "claude" {
				_ = exec.CommandContext(ctx, hcBin, "keys", addr, "ctrl+c", "ctrl+c").Run()
			} else {
				_ = exec.CommandContext(ctx, hcBin, "keys", addr, "ctrl+d").Run()
			}
		} else if attempt == 12 && opts.Force && oldPID > 0 {
			machine, _, isRemote := strings.Cut(addr, "/")
			if isRemote {
				_ = exec.CommandContext(ctx, hcBin, "exec", "--on", machine, "--", "kill", "-TERM", strconv.Itoa(oldPID)).Run()
			} else {
				_ = syscall.Kill(oldPID, syscall.SIGTERM)
			}
		}
	}
	if !droppedToShell {
		sr.Status = "failed"
		sr.Message = fmt.Sprintf("old %s (pid %d) did not exit", harness, oldPID)
		_ = UpsertScheduledRestart(sr)
		return sr, fmt.Errorf("%s: old %s (pid %d) did not exit", addr, harness, oldPID)
	}

	// Phase 3: Relaunch in-place with updated binary & resume conversation
	sr.Message = "relaunching on updated harness"
	_ = UpsertScheduledRestart(sr)
	time.Sleep(600 * time.Millisecond)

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
	sr.Message = "restarted on updated " + harness
	_ = UpsertScheduledRestart(sr)
	return sr, nil
}

// SpawnDetachedRestart launches `liv harnesses restart --worker ...` in a detached session so
// idle-waiting survives CLI/Herdr exec completion and updates restarts.json live.
func SpawnDetachedRestart(addr string, opts RestartOptions) (*ScheduledRestart, error) {
	// Cancel any existing watcher for this address first
	CancelScheduledRestart(addr)

	exe, err := os.Executable()
	if err != nil {
		exe = "liv"
	}
	args := []string{"harnesses", "restart", "--worker", "--poll", opts.PollInterval.String(), "--timeout", opts.Timeout.String()}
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
