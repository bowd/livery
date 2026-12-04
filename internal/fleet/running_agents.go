package fleet

import (
	"bytes"
	"context"
	"encoding/base64"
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
find_claude_session() {
  pid="$1"
  for sf in "$HOME/.claude/sessions/$pid.json" "$HOME"/.local/share/livery/homes/claude/*/sessions/"$pid.json" "$HOME"/.local/share/agent-config/homes/claude/*/sessions/"$pid.json"; do
    if [ -f "$sf" ]; then
      s=$(sed -n 's/.*"sessionId"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' "$sf" | head -n 1 || true)
      if [ -n "$s" ]; then
        printf '%%s\n' "$s"
        return 0
      fi
    fi
  done
  return 1
}
is_shell_name() {
  b=$(basename "$1" 2>/dev/null || echo "$1")
  case "$b" in
    sh|bash|dash|zsh|fish|ksh|ash|csh|tcsh) return 0 ;;
    *) return 1 ;;
  esac
}
find_harness_child_linux() {
  cur="$1"
  depth="${2:-0}"
  [ "$depth" -ge 4 ] && return 1
  kids=$(ps -o pid= --ppid "$cur" 2>/dev/null || true)
  for k in $kids; do
    kexe=$(readlink "/proc/$k/exe" 2>/dev/null || true)
    kcomm=$(cat "/proc/$k/comm" 2>/dev/null || true)
    case "$kexe $kcomm" in
      *claude*|*codex*|*agy*|*opencode*|*antigravity*)
        if ! is_shell_name "$kexe" && ! is_shell_name "$kcomm"; then
          printf '%%s\n' "$k"
          return 0
        fi ;;
    esac
    if is_shell_name "$kexe" || is_shell_name "$kcomm"; then
      if found=$(find_harness_child_linux "$k" $((depth + 1))); then
        printf '%%s\n' "$found"
        return 0
      fi
    fi
  done
  return 1
}
find_harness_child_mac() {
  cur="$1"
  depth="${2:-0}"
  [ "$depth" -ge 4 ] && return 1
  kids=$(pgrep -P "$cur" 2>/dev/null || true)
  for k in $kids; do
    kcmd=$(ps -o comm= -p "$k" 2>/dev/null || true)
    kargs=$(ps -o args= -p "$k" 2>/dev/null || true)
    case "$kcmd $kargs" in
      *claude*|*codex*|*agy*|*opencode*|*antigravity*)
        if ! is_shell_name "$kcmd"; then
          printf '%%s\n' "$k"
          return 0
        fi ;;
    esac
    if is_shell_name "$kcmd"; then
      if found=$(find_harness_child_mac "$k" $((depth + 1))); then
        printf '%%s\n' "$found"
        return 0
      fi
    fi
  done
  return 1
}
extract_profile_from_kv() {
  prof=""
  gw=0
  while IFS= read -r kv; do
    case "$kv" in
      CLAUDE_CONFIG_DIR=*/homes/claude/*)
        id=${kv#*/homes/claude/}
        id=${id%%%%/*}
        prof=${id#claude-}
        [ -n "$prof" ] && break ;;
      CODEX_HOME=*/homes/codex/*)
        id=${kv#*/homes/codex/}
        id=${id%%%%/*}
        prof=${id#codex-}
        [ -n "$prof" ] && break ;;
      OPENCODE_CONFIG_DIR=*/homes/opencode/*)
        id=${kv#*/homes/opencode/}
        id=${id%%%%/*}
        prof=${id#opencode-}
        [ -n "$prof" ] && break ;;
      ANTHROPIC_BASE_URL=http*)
        gw=1 ;;
    esac
  done
  if [ -n "$prof" ]; then
    printf '%%s\n' "$prof"
  elif [ "$gw" -eq 1 ]; then
    printf 'gateway\n'
  fi
}
if [ -n %q ]; then
  if [ "$OS" = "linux" ]; then
    for pid in %s; do
      rpid="$pid"
      exe=$(readlink "/proc/$pid/exe" 2>/dev/null || true)
      if is_shell_name "$exe"; then
        if child=$(find_harness_child_linux "$pid" 0); then
          rpid="$child"
          exe=$(readlink "/proc/$rpid/exe" 2>/dev/null || true)
          printf 'REALPID|%%s|%%s\n' "$pid" "$rpid"
          if [ -r "/proc/$rpid/cmdline" ]; then
            ab64=$(base64 < "/proc/$rpid/cmdline" 2>/dev/null | tr -d '\n' || true)
            [ -n "$ab64" ] && printf 'ARGVB64|%%s|%%s\n' "$pid" "$ab64"
          fi
        fi
      fi
      age=$(ps -o etimes= -p "$rpid" 2>/dev/null | tr -d ' ' || echo 0)
      printf 'PROC|%%s|%%s|%%s\n' "$pid" "$age" "$exe"
      if [ -r "/proc/$rpid/environ" ]; then
        prof=$(tr '\0' '\n' < "/proc/$rpid/environ" 2>/dev/null | extract_profile_from_kv || true)
        [ -n "$prof" ] && printf 'PROF|%%s|%%s\n' "$pid" "$prof"
      fi
      sess=$(find_claude_session "$rpid" || true)
      if [ -z "$sess" ] && [ -d "/proc/$rpid/fd" ]; then
        for fd in "/proc/$rpid/fd"/*; do
          t=$(readlink "$fd" 2>/dev/null || true)
          case "$t" in
            */antigravity-cli/conversations/*.db*|*/antigravity-cli/brain/*)
              sess=$(printf '%%s\n' "$t" | sed -nE 's|.*/(conversations|brain)/([0-9a-fA-F-]{32,36}).*|\2|p' | head -n 1 || true)
              [ -n "$sess" ] && break ;;
            */sessions/*rollout-*.jsonl)
              sess=$(printf '%%s\n' "$t" | sed -nE 's|.*([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})\.jsonl$|\1|p' | head -n 1 || true)
              [ -n "$sess" ] && break ;;
          esac
        done
      fi
      [ -n "$sess" ] && printf 'SESS|%%s|%%s\n' "$pid" "$sess"
    done
  else
    # macOS: batch lsof for txt paths + open session/conversation files + ps elapsed time & env profile
    for pid in %s; do
      rpid="$pid"
      pcomm=$(ps -o comm= -p "$pid" 2>/dev/null || true)
      if is_shell_name "$pcomm"; then
        if child=$(find_harness_child_mac "$pid" 0); then
          rpid="$child"
          printf 'REALPID|%%s|%%s\n' "$pid" "$rpid"
          cargs=$(ps -o args= -p "$rpid" 2>/dev/null || true)
          [ -n "$cargs" ] && printf 'ARGVS|%%s|%%s\n' "$pid" "$cargs"
        fi
      fi
      et=$(ps -o etime= -p "$rpid" 2>/dev/null | tr -d ' ' || true)
      exe=$(lsof -a -p "$rpid" -d txt -Fn 2>/dev/null | awk '/^n/ { p=substr($0,2); if (p ~ /(claude|codex|agy|opencode)/ && p !~ /\.(dylib|so|node|sqlite|db|lock)/) { print p; exit } }' || true)
      printf 'PROCMAC|%%s|%%s|%%s\n' "$pid" "$et" "$exe"
      prof=$(ps eww -o command= -p "$rpid" 2>/dev/null | tr ' ' '\n' | extract_profile_from_kv || true)
      [ -n "$prof" ] && printf 'PROF|%%s|%%s\n' "$pid" "$prof"
      sess=$(find_claude_session "$rpid" || true)
      if [ -z "$sess" ]; then
        sess=$(lsof -a -p "$rpid" -Fn 2>/dev/null | awk '/^n/ {
          p=substr($0,2);
          if (index(p, "antigravity-cli/conversations/") > 0 || index(p, "antigravity-cli/brain/") > 0) {
            s=p;
            sub(/.*antigravity-cli\/(conversations|brain)\//, "", s);
            sub(/(\.db.*|\/.*)$/, "", s);
            if (length(s) >= 32 && s ~ /^[0-9a-fA-F-]+$/) { print s; exit }
          }
          if (index(p, "rollout-") > 0 && p ~ /\.jsonl$/) {
            s=p;
            sub(/\.jsonl$/, "", s);
            if (length(s) >= 36) {
              u=substr(s, length(s)-35);
              if (u ~ /^[0-9a-fA-F-]+$/) { print u; exit }
            }
          }
        }' || true)
      fi
      [ -n "$sess" ] && printf 'SESS|%%s|%%s\n' "$pid" "$sess"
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
		if strings.HasPrefix(ln, "REALPID|") {
			parts := strings.SplitN(ln, "|", 3)
			if len(parts) == 3 {
				pid, _ := strconv.Atoi(parts[1])
				rpid, _ := strconv.Atoi(parts[2])
				if pid > 0 && rpid > 0 {
					pm := res.Procs[pid]
					pm.RealPID = rpid
					res.Procs[pid] = pm
				}
			}
			continue
		}
		if strings.HasPrefix(ln, "ARGVB64|") {
			parts := strings.SplitN(ln, "|", 3)
			if len(parts) == 3 {
				pid, _ := strconv.Atoi(parts[1])
				if raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(parts[2])); err == nil && pid > 0 {
					var argv []string
					for _, seg := range bytes.Split(raw, []byte{0}) {
						if len(seg) > 0 {
							argv = append(argv, string(seg))
						}
					}
					if len(argv) > 0 {
						pm := res.Procs[pid]
						pm.Argv = argv
						res.Procs[pid] = pm
					}
				}
			}
			continue
		}
		if strings.HasPrefix(ln, "ARGVS|") {
			parts := strings.SplitN(ln, "|", 3)
			if len(parts) == 3 {
				pid, _ := strconv.Atoi(parts[1])
				if fields := strings.Fields(parts[2]); len(fields) > 0 && pid > 0 {
					pm := res.Procs[pid]
					pm.Argv = fields
					res.Procs[pid] = pm
				}
			}
			continue
		}
		if strings.HasPrefix(ln, "PROC|") {
			parts := strings.SplitN(ln, "|", 4)
			if len(parts) == 4 {
				pid, _ := strconv.Atoi(parts[1])
				age, _ := strconv.ParseInt(parts[2], 10, 64)
				pm := res.Procs[pid]
				pm.Exe = parts[3]
				pm.AgeS = age
				pm.Start = nowEpoch - age
				res.Procs[pid] = pm
			}
			continue
		}
		if strings.HasPrefix(ln, "PROCMAC|") {
			parts := strings.SplitN(ln, "|", 4)
			if len(parts) == 4 {
				pid, _ := strconv.Atoi(parts[1])
				age := parsePSEtime(parts[2])
				pm := res.Procs[pid]
				pm.Exe = parts[3]
				pm.AgeS = age
				pm.Start = nowEpoch - age
				res.Procs[pid] = pm
			}
			continue
		}
		if strings.HasPrefix(ln, "PROF|") {
			parts := strings.SplitN(ln, "|", 3)
			if len(parts) == 3 {
				pid, _ := strconv.Atoi(parts[1])
				prof := strings.TrimSpace(parts[2])
				if pid > 0 && prof != "" {
					pm := res.Procs[pid]
					pm.Profile = prof
					res.Procs[pid] = pm
				}
			}
			continue
		}
		if strings.HasPrefix(ln, "SESS|") {
			parts := strings.SplitN(ln, "|", 3)
			if len(parts) == 3 {
				pid, _ := strconv.Atoi(parts[1])
				sess := strings.TrimSpace(parts[2])
				if pid > 0 && sess != "" {
					pm := res.Procs[pid]
					pm.SessionID = sess
					res.Procs[pid] = pm
				}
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
		effArgv := g.Foreground.Argv
		if len(pm.Argv) > 0 {
			effArgv = pm.Argv
		}
		effPID := g.Foreground.PID
		if pm.RealPID > 0 {
			effPID = pm.RealPID
		}
		stale, runVer, reason := EvaluateAgentStaleness(h, g.Foreground.Name, pm, bm)
		where := c.where
		if where == "" && g.Labels != nil {
			where = g.Labels["where"]
		}
		cwd := g.Foreground.CWD
		if cwd == "" {
			cwd = g.CWD
		}
		sessID := pm.SessionID
		if sessID == "" {
			sessID = ExtractArgvSessionID(h, effArgv)
		}
		resumeCmd := BuildResumeCommandWithProfile(h, g.Argv, effArgv, g.CWD, cwd, sessID, pm.Profile)
		ra := RunningAgent{
			Address:          c.addr,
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
		pr := probeMachineProcs(ctx, hcBin, machine, []int{g.Foreground.PID})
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
		pr := probeMachineProcs(ctx, hcBin, machine, []int{oldPID})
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
