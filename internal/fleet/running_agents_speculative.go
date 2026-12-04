package fleet

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

type cachedMachineProbe struct {
	ProbedAt int64            `json:"probed_at"`
	Probe    machineProcProbe `json:"probe"`
}

type agentProcCache struct {
	Machines map[string]cachedMachineProbe `json:"machines"`
}

func agentProcCachePath() string {
	if xdg := strings.TrimSpace(os.Getenv("XDG_CACHE_HOME")); xdg != "" {
		return filepath.Join(xdg, "livery", "agent-proc-cache.json")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".cache", "livery", "agent-proc-cache.json")
}

func agentRefreshLockPath() string {
	return filepath.Join(filepath.Dir(agentProcCachePath()), "agent-proc-refresh.lock")
}

func loadAgentProcCache() agentProcCache {
	out := agentProcCache{Machines: map[string]cachedMachineProbe{}}
	b, err := os.ReadFile(agentProcCachePath())
	if err != nil {
		return out
	}
	var doc agentProcCache
	if err := json.Unmarshal(b, &doc); err != nil || doc.Machines == nil {
		return out
	}
	return doc
}

func saveAgentProcCache(probes map[string]machineProcProbe) {
	if len(probes) == 0 {
		return
	}
	now := time.Now().Unix()
	doc := loadAgentProcCache()
	for m, pr := range probes {
		if len(pr.Bins) == 0 && len(pr.Procs) == 0 {
			continue
		}
		// Keep cached snapshot compact (omit volatile resume-only fields)
		cleanProcs := make(map[int]procMeta, len(pr.Procs))
		for pid, pm := range pr.Procs {
			cleanProcs[pid] = procMeta{
				RealPID: pm.RealPID,
				Exe:     pm.Exe,
				AgeS:    pm.AgeS,
				Start:   pm.Start,
			}
		}
		doc.Machines[m] = cachedMachineProbe{
			ProbedAt: now,
			Probe: machineProcProbe{
				Bins:  pr.Bins,
				Procs: cleanProcs,
			},
		}
	}
	// Prune stale machine entries older than 24h
	for m, entry := range doc.Machines {
		if now-entry.ProbedAt > 86400 {
			delete(doc.Machines, m)
		}
	}
	writeAgentProcCacheDoc(doc)
}

func writeAgentProcCacheDoc(doc agentProcCache) {
	p := agentProcCachePath()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return
	}
	b, err := json.Marshal(doc)
	if err != nil {
		return
	}
	b = append(b, '\n')
	tmp, err := os.CreateTemp(filepath.Dir(p), ".agent-proc-*.json")
	if err != nil {
		return
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return
	}
	_ = os.Rename(tmpName, p)
}

// InvalidateAgentProcPID removes a restarted PID from the probe cache and marks its
// machine for background revalidation on the next `liv agent ls` without forcing a cold miss.
func InvalidateAgentProcPID(machine string, pid int) {
	doc := loadAgentProcCache()
	entry, ok := doc.Machines[machine]
	if !ok {
		return
	}
	if pid > 0 {
		delete(entry.Probe.Procs, pid)
	}
	entry.ProbedAt = 0
	doc.Machines[machine] = entry
	writeAgentProcCacheDoc(doc)
}

// TryAcquireAgentRefreshLock takes a non-blocking exclusive flock on the refresh lock file.
// Returns an unlock function if acquired, or nil if another refresh is already running.
func TryAcquireAgentRefreshLock() func() {
	lp := agentRefreshLockPath()
	if err := os.MkdirAll(filepath.Dir(lp), 0o755); err != nil {
		return nil
	}
	f, err := os.OpenFile(lp, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil
	}
	// Update mtime so concurrent CLI invocations skip redundant forks
	_ = os.Chtimes(lp, time.Now(), time.Now())
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}
}

// SpawnDetachedAgentRefresh launches a silent background `liv agent _refresh` process
// to revalidate per-machine binary/PID staleness without blocking the CLI.
func SpawnDetachedAgentRefresh() {
	lp := agentRefreshLockPath()
	if st, err := os.Stat(lp); err == nil && time.Since(st.ModTime()) < 5*time.Second {
		return
	}
	exe, err := os.Executable()
	if err != nil || exe == "" {
		return
	}
	cmd := exec.Command(exe, "agent", "_refresh")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return
	}
	_ = cmd.Process.Release()
}

var semverCommRe = regexp.MustCompile(`^\d+\.\d+\.\d+$`)

func isSemverComm(s string) bool {
	return semverCommRe.MatchString(strings.TrimSpace(s))
}

func agentProbeHintPath() string {
	if xdg := strings.TrimSpace(os.Getenv("XDG_CACHE_HOME")); xdg != "" {
		return filepath.Join(xdg, "livery", "agent-probe-hint.json")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".cache", "livery", "agent-probe-hint.json")
}

// loadAgentProbeHints returns the last-seen {machine -> sorted harnesses} map so we can
// launch per-machine process probes speculatively at T=0 in parallel with `hc connect`
// `terminal.list`, overlapping both network round-trips.
func loadAgentProbeHints() map[string][]string {
	b, err := os.ReadFile(agentProbeHintPath())
	if err != nil {
		return map[string][]string{"": {"agy", "claude", "codex", "opencode"}}
	}
	var raw map[string][]string
	if err := json.Unmarshal(b, &raw); err != nil || len(raw) == 0 {
		return map[string][]string{"": {"agy", "claude", "codex", "opencode"}}
	}
	out := make(map[string][]string, len(raw))
	for m, hs := range raw {
		out[m] = normalizeProbeHarnesses(hs)
	}
	return out
}

func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func saveAgentProbeHints(prev, next map[string][]string) {
	if len(next) == 0 {
		return
	}
	norm := make(map[string][]string, len(next))
	for m, hs := range next {
		norm[m] = normalizeProbeHarnesses(hs)
	}
	same := len(prev) == len(norm)
	if same {
		for m, hs := range norm {
			if !equalStringSlices(prev[m], hs) {
				same = false
				break
			}
		}
	}
	if same {
		return
	}
	p := agentProbeHintPath()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return
	}
	b, err := json.Marshal(norm)
	if err != nil {
		return
	}
	b = append(b, '\n')
	tmp, err := os.CreateTemp(filepath.Dir(p), ".agent-hint-*.json")
	if err != nil {
		return
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(b); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return
	}
	_ = os.Rename(tmpName, p)
}

func mergeMachineProbe(dst *machineProcProbe, src machineProcProbe) {
	if dst.Bins == nil {
		dst.Bins = map[string]binMeta{}
	}
	if dst.Procs == nil {
		dst.Procs = map[int]procMeta{}
	}
	for k, v := range src.Bins {
		dst.Bins[k] = v
	}
	for k, v := range src.Procs {
		dst.Procs[k] = v
	}
}

// probeLocalSpeculative discovers installed binaries and all running harness processes
// owned by the current user on the local host without waiting for `terminal.list` PIDs.
func probeLocalSpeculative(ctx context.Context, harnesses []string, includeResume bool) machineProcProbe {
	res := machineProcProbe{
		Bins:  map[string]binMeta{},
		Procs: map[int]procMeta{},
	}

	var binWG sync.WaitGroup
	binWG.Add(1)
	go func() {
		defer binWG.Done()
		res.Bins = probeLocalBins(ctx, harnesses)
	}()

	nowEpoch := time.Now().Unix()
	home, _ := os.UserHomeDir()
	uidStr := strconv.Itoa(os.Getuid())

	if runtime.GOOS == "darwin" {
		// One ps call scoped to current UID gives all processes, parent PIDs, etime, and comm.
		psOut, err := exec.CommandContext(ctx, "ps", "-u", uidStr, "-o", "pid=,ppid=,etime=,comm=").Output()
		if err != nil {
			binWG.Wait()
			return res
		}
		rows := parsePSRows(string(psOut))
		var hPIDs []int
		for _, r := range rows {
			if isShellNameGo(r.comm) {
				continue
			}
			if looksLikeHarnessProc(r.comm) || isSemverComm(filepath.Base(r.comm)) {
				hPIDs = append(hPIDs, r.pid)
			}
		}
		if len(hPIDs) == 0 {
			binWG.Wait()
			return res
		}
		sort.Ints(hPIDs)

		// Walk up shell ancestors (up to 4 hops) so shell-wrapped Herdr foreground PIDs map directly.
		shellToHarness := map[int]int{}
		var shellWrappedHarns []int
		wrappedSeen := map[int]bool{}
		for _, hp := range hPIDs {
			cur := rows[hp].ppid
			for hop := 0; hop < 4 && cur > 1; hop++ {
				pr, ok := rows[cur]
				if !ok || !isShellNameGo(pr.comm) {
					break
				}
				if _, taken := shellToHarness[cur]; !taken {
					shellToHarness[cur] = hp
					if !wrappedSeen[hp] {
						wrappedSeen[hp] = true
						shellWrappedHarns = append(shellWrappedHarns, hp)
					}
				}
				cur = pr.ppid
			}
		}

		hCSV := joinPIDsCSV(hPIDs)
		var txtByPID map[int]string
		profByPID := map[int]string{}
		sessByPID := map[int]string{}
		argvByPID := map[int][]string{}

		var needLsofSess []int
		if includeResume {
			for _, hp := range hPIDs {
				if s := findClaudeSessionLocal(home, hp); s != "" {
					sessByPID[hp] = s
				} else {
					needLsofSess = append(needLsofSess, hp)
				}
			}
		}

		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			out, _ := exec.CommandContext(ctx, "lsof", "-n", "-P", "-a", "-p", hCSV, "-d", "txt", "-Fpn").Output()
			txtByPID = parseLsofFpn(string(out), func(p string) string {
				if isHarnessExecutablePath(p) {
					return p
				}
				return ""
			})
		}()
		if includeResume {
			wg.Add(1)
			go func() {
				defer wg.Done()
				out, _ := exec.CommandContext(ctx, "ps", "eww", "-o", "pid=,command=", "-p", hCSV).Output()
				for _, ln := range strings.Split(string(out), "\n") {
					ln = strings.TrimSpace(ln)
					if idx := strings.IndexAny(ln, " \t"); idx > 0 {
						if p, err := strconv.Atoi(ln[:idx]); err == nil && p > 0 {
							if prof := extractProfileFromKVs(strings.Fields(ln[idx+1:])); prof != "" {
								profByPID[p] = prof
							}
						}
					}
				}
			}()
			if needCSV := joinPIDsCSV(needLsofSess); needCSV != "" {
				wg.Add(1)
				go func() {
					defer wg.Done()
					out, _ := exec.CommandContext(ctx, "lsof", "-n", "-P", "-a", "-p", needCSV, "-Fpn").Output()
					for p, s := range parseLsofFpn(string(out), extractSessionIDFromOpenPath) {
						sessByPID[p] = s
					}
				}()
			}
			if wCSV := joinPIDsCSV(shellWrappedHarns); wCSV != "" {
				wg.Add(1)
				go func() {
					defer wg.Done()
					out, _ := exec.CommandContext(ctx, "ps", "-o", "pid=,args=", "-p", wCSV).Output()
					for _, ln := range strings.Split(string(out), "\n") {
						ln = strings.TrimSpace(ln)
						if idx := strings.IndexAny(ln, " \t"); idx > 0 {
							if p, err := strconv.Atoi(ln[:idx]); err == nil && p > 0 {
								if fields := strings.Fields(ln[idx+1:]); len(fields) > 0 {
									argvByPID[p] = fields
								}
							}
						}
					}
				}()
			}
		}
		wg.Wait()

		for _, hp := range hPIDs {
			age := parsePSEtime(rows[hp].etime)
			res.Procs[hp] = procMeta{
				Exe:       txtByPID[hp],
				AgeS:      age,
				Start:     nowEpoch - age,
				Profile:   profByPID[hp],
				SessionID: sessByPID[hp],
			}
		}
		for sp, hp := range shellToHarness {
			pm := res.Procs[hp]
			pm.RealPID = hp
			pm.Argv = argvByPID[hp]
			res.Procs[sp] = pm
		}

		binWG.Wait()
		return res
	}

	// Native Linux local speculative probe: pure /proc scan (zero subprocesses).
	if runtime.GOOS == "linux" {
		upBytes, err := os.ReadFile("/proc/uptime")
		if err != nil {
			binWG.Wait()
			return res
		}
		upFields := strings.Fields(string(upBytes))
		if len(upFields) == 0 {
			binWG.Wait()
			return res
		}
		uptime, _ := strconv.ParseFloat(upFields[0], 64)
		const clkTck = 100.0
		myUID := uint32(os.Getuid())

		entries, err := os.ReadDir("/proc")
		if err != nil {
			binWG.Wait()
			return res
		}
		type lProc struct {
			ppid int
			comm string
			age  int64
		}
		all := map[int]lProc{}
		var hPIDs []int
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			pid, err := strconv.Atoi(e.Name())
			if err != nil || pid <= 0 {
				continue
			}
			info, err := e.Info()
			if err != nil {
				continue
			}
			if st, ok := info.Sys().(*syscall.Stat_t); ok && st.Uid != myUID {
				continue
			}
			statB, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
			if err != nil {
				continue
			}
			s := string(statB)
			lp := strings.IndexByte(s, '(')
			rp := strings.LastIndexByte(s, ')')
			if lp < 0 || rp <= lp || rp+2 >= len(s) {
				continue
			}
			comm := s[lp+1 : rp]
			fields := strings.Fields(s[rp+2:])
			if len(fields) < 20 {
				continue
			}
			ppid, _ := strconv.Atoi(fields[1])
			startTicks, _ := strconv.ParseFloat(fields[19], 64)
			age := int64(uptime - startTicks/clkTck)
			if age < 0 {
				age = 0
			}
			all[pid] = lProc{ppid: ppid, comm: comm, age: age}
			if !isShellNameGo(comm) {
				matched := looksLikeHarnessProc(comm) || isSemverComm(comm)
				if !matched {
					low := strings.ToLower(comm)
					if low == "node" || low == "bun" || low == "mainthread" {
						if exe, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid)); err == nil && looksLikeHarnessProc(exe) {
							matched = true
						}
					}
				}
				if matched {
					hPIDs = append(hPIDs, pid)
				}
			}
		}
		sort.Ints(hPIDs)
		claimedShells := map[int]bool{}
		for _, hp := range hPIDs {
			exe, _ := os.Readlink(fmt.Sprintf("/proc/%d/exe", hp))
			pm := procMeta{
				Exe:   exe,
				AgeS:  all[hp].age,
				Start: nowEpoch - all[hp].age,
			}
			if includeResume {
				if raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", hp)); err == nil {
					var kvs []string
					for _, seg := range bytes.Split(raw, []byte{0}) {
						if len(seg) > 0 {
							kvs = append(kvs, string(seg))
						}
					}
					pm.Profile = extractProfileFromKVs(kvs)
				}
				pm.SessionID = findClaudeSessionLocal(home, hp)
				if pm.SessionID == "" {
					if fds, err := os.ReadDir(fmt.Sprintf("/proc/%d/fd", hp)); err == nil {
						for _, fe := range fds {
							if target, err := os.Readlink(fmt.Sprintf("/proc/%d/fd/%s", hp, fe.Name())); err == nil {
								if s := extractSessionIDFromOpenPath(target); s != "" {
									pm.SessionID = s
									break
								}
							}
						}
					}
				}
			}
			res.Procs[hp] = pm

			cur := all[hp].ppid
			var hpArgv []string
			argvLoaded := false
			for hop := 0; hop < 4 && cur > 1; hop++ {
				pr, ok := all[cur]
				if !ok || !isShellNameGo(pr.comm) {
					break
				}
				if !claimedShells[cur] {
					claimedShells[cur] = true
					if includeResume && !argvLoaded {
						argvLoaded = true
						if raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", hp)); err == nil {
							for _, seg := range bytes.Split(raw, []byte{0}) {
								if len(seg) > 0 {
									hpArgv = append(hpArgv, string(seg))
								}
							}
						}
					}
					spm := pm
					spm.RealPID = hp
					spm.Argv = hpArgv
					res.Procs[cur] = spm
				}
				cur = pr.ppid
			}
		}
	}

	binWG.Wait()
	return res
}

// buildRemoteSpeculativeScript generates a fast single-pass remote Linux `/proc` scanner
// (Python 3) that probes installed binaries + all harness processes owned by the remote user
// in ~35ms remote CPU without spawning `ps`, `ls`, `awk`, or `readlink`. On non-Linux hosts
// or hosts without python3, it exits cleanly so exact-PID fallback handles them.
func buildRemoteSpeculativeScript(harnesses []string, includeResume bool) string {
	norm := normalizeProbeHarnesses(harnesses)
	var pyHarns []string
	for _, h := range norm {
		pyHarns = append(pyHarns, strconv.Quote(h))
	}
	resumePy := "False"
	if includeResume {
		resumePy = "True"
	}
	return fmt.Sprintf(`[ "$(uname -s)" = "Linux" ] && command -v python3 >/dev/null 2>&1 || exit 0
exec python3 - <<'PY_SPEC_PROBE_EOF'
import base64, glob, json, os, re, subprocess, time

HARNESSES = (%s,)
RESUME = %s

uid = os.getuid()
print(f"NOW={int(time.time())}")

home = os.path.expanduser("~")
extra_dirs = [
    f"{home}/.local/bin",
    f"{home}/.opencode/bin",
    f"{home}/.claude/local",
    f"{home}/.codex/packages/standalone/current/bin",
    "/opt/homebrew/bin",
    "/usr/local/bin",
]
dirs = []
seen_d = set()
for d in extra_dirs + os.environ.get("PATH", "").split(":"):
    if d and d not in seen_d:
        seen_d.add(d)
        dirs.append(d)

cache_path = os.path.join(os.environ.get("XDG_CACHE_HOME") or f"{home}/.cache", "livery", "bin-ver-cache.tsv")
cache = {}
try:
    with open(cache_path) as f:
        for ln in f:
            p = ln.rstrip("\n").split("\t", 3)
            if len(p) == 4 and p[3]:
                cache[(p[0], p[1], p[2])] = p[3]
except OSError:
    pass

ver_re = re.compile(r"/(?:versions|releases)/v?(\d+\.\d+\.\d+)(?:[-+/]|$)")
misses = []
for h in HARNESSES:
    found = None
    for d in dirs:
        cand = os.path.join(d, h)
        try:
            st = os.stat(cand)
            if not (st.st_mode & 0o111) or os.path.isdir(cand):
                continue
            with open(cand, "rb") as f:
                if b"Managed by livery" in f.read(256):
                    continue
            found = (cand, st)
            break
        except OSError:
            continue
    if not found:
        continue
    b, st = found
    r = os.path.realpath(b)
    m = str(int(st.st_mtime))
    mm = ver_re.search(r)
    v = mm.group(1) if mm else cache.get((b, r, m), "")
    if v:
        print(f"BIN|{h}|{b}|{r}|{m}|{v}")
    else:
        misses.append((h, b, r, m))

if misses:
    procs = [
        (item, subprocess.Popen([item[1], "--version"], stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True))
        for item in misses
    ]
    dirty = False
    for (h, b, r, m), pr in procs:
        try:
            out = (pr.communicate(timeout=4)[0] or "").splitlines()
        except Exception:
            pr.kill()
            out = []
        v = out[0].replace("\t", " ").replace("\r", "").strip() if out else ""
        print(f"BIN|{h}|{b}|{r}|{m}|{v}")
        if v:
            cache[(b, r, m)] = v
            dirty = True
    if dirty:
        try:
            os.makedirs(os.path.dirname(cache_path), exist_ok=True)
            tmp = f"{cache_path}.tmp.{os.getpid()}"
            with open(tmp, "w") as f:
                for (cb, cr, cm), cv in sorted(cache.items()):
                    f.write(f"{cb}\t{cr}\t{cm}\t{cv}\n")
            os.replace(tmp, cache_path)
        except OSError:
            pass

with open("/proc/uptime") as f:
    up = float(f.read().split()[0])
clk = os.sysconf("SC_CLK_TCK")
SHELLS = {"sh", "bash", "dash", "zsh", "fish", "ksh", "ash", "csh", "tcsh"}
HARN = ("claude", "codex", "agy", "opencode", "antigravity")
ver_comm_re = re.compile(r"^\d+\.\d+\.\d+$")
agy_sess_re = re.compile(r"antigravity-cli/(?:conversations|brain)/([0-9a-fA-F-]{32,36})(?:\.db|/|$)")
codex_sess_re = re.compile(r"rollout-.*([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})\.jsonl$")

ppid_map = {}
comm_map = {}
age_map = {}
exe_map = {}
harns = []

for name in os.listdir("/proc"):
    if not name.isdigit():
        continue
    p = "/proc/" + name
    try:
        if os.stat(p).st_uid != uid:
            continue
        with open(p + "/stat") as f:
            stat = f.read()
        lp = stat.find("(")
        rp = stat.rfind(")")
        if lp < 0 or rp <= lp:
            continue
        comm = stat[lp + 1 : rp]
        fields = stat[rp + 2 :].split()
        if len(fields) < 20:
            continue
        pid = int(name)
        ppid = int(fields[1])
        age = max(0, int(up - int(fields[19]) / clk))
        ppid_map[pid] = ppid
        comm_map[pid] = comm
        age_map[pid] = age
        low = comm.lower()
        if low in SHELLS:
            continue
        matched = any(k in low for k in HARN) or bool(ver_comm_re.match(comm))
        if not matched and low in ("node", "bun", "mainthread"):
            try:
                exe = os.readlink(p + "/exe")
                if any(k in exe.lower() for k in HARN):
                    exe_map[pid] = exe
                    matched = True
            except OSError:
                pass
        if matched:
            harns.append(pid)
    except OSError:
        pass

def extract_profile(pid):
    try:
        with open(f"/proc/{pid}/environ", "rb") as f:
            raw = f.read()
    except OSError:
        return ""
    gw = False
    for seg in raw.split(b"\0"):
        if not seg:
            continue
        try:
            kv = seg.decode("utf-8", "ignore")
        except Exception:
            continue
        if kv.startswith("CLAUDE_CONFIG_DIR=") and "/homes/claude/" in kv:
            id_ = kv.split("/homes/claude/", 1)[1].split("/", 1)[0]
            p = id_[7:] if id_.startswith("claude-") else id_
            if p:
                return p
        elif kv.startswith("CODEX_HOME=") and "/homes/codex/" in kv:
            id_ = kv.split("/homes/codex/", 1)[1].split("/", 1)[0]
            p = id_[6:] if id_.startswith("codex-") else id_
            if p:
                return p
        elif kv.startswith("OPENCODE_CONFIG_DIR=") and "/homes/opencode/" in kv:
            id_ = kv.split("/homes/opencode/", 1)[1].split("/", 1)[0]
            p = id_[9:] if id_.startswith("opencode-") else id_
            if p:
                return p
        elif kv.startswith("ANTHROPIC_BASE_URL=http"):
            gw = True
    return "gateway" if gw else ""

def find_session(pid):
    cands = [f"{home}/.claude/sessions/{pid}.json"] + glob.glob(
        f"{home}/.local/share/livery/homes/claude/*/sessions/{pid}.json"
    )
    for sf in cands:
        try:
            with open(sf) as f:
                doc = json.load(f)
            sid = (doc.get("sessionId") or "").strip()
            if sid:
                return sid
        except Exception:
            continue
    try:
        fd_dir = f"/proc/{pid}/fd"
        for fn in os.listdir(fd_dir):
            try:
                t = os.readlink(f"{fd_dir}/{fn}")
            except OSError:
                continue
            if "antigravity-cli/" in t:
                m = agy_sess_re.search(t)
                if m:
                    return m.group(1)
            elif "rollout-" in t and t.endswith(".jsonl"):
                m = codex_sess_re.search(t)
                if m:
                    return m.group(1)
    except OSError:
        pass
    return ""

harns.sort()
claimed_shells = set()
for hpid in harns:
    exe = exe_map.get(hpid)
    if exe is None:
        try:
            exe = os.readlink(f"/proc/{hpid}/exe")
        except OSError:
            exe = ""
    print(f"EXE|{hpid}|{hpid}|{exe}")
    print(f"AGE|{hpid}|{age_map[hpid]}")
    if RESUME:
        prof = extract_profile(hpid)
        if prof:
            print(f"PROFR|{hpid}|{prof}")
        sess = find_session(hpid)
        if sess:
            print(f"SESSR|{hpid}|{sess}")
    cur = ppid_map.get(hpid, 0)
    ab64 = None
    for _ in range(4):
        if cur <= 1 or cur not in comm_map:
            break
        if comm_map[cur] not in SHELLS:
            break
        if cur not in claimed_shells:
            claimed_shells.add(cur)
            print(f"REALPID|{cur}|{hpid}")
            print(f"EXE|{cur}|{hpid}|{exe}")
            if RESUME:
                if ab64 is None:
                    try:
                        with open(f"/proc/{hpid}/cmdline", "rb") as f:
                            raw_cmd = f.read()
                        ab64 = base64.b64encode(raw_cmd).decode("ascii") if raw_cmd else ""
                    except OSError:
                        ab64 = ""
                if ab64:
                    print(f"ARGVB64|{cur}|{ab64}")
        cur = ppid_map.get(cur, 0)
PY_SPEC_PROBE_EOF
`, strings.Join(pyHarns, ", "), resumePy)
}

func probeRemoteSpeculative(ctx context.Context, hcBin, machine string, harnesses []string, includeResume bool) machineProcProbe {
	script := buildRemoteSpeculativeScript(harnesses, includeResume)
	cmd := exec.CommandContext(ctx, hcBin, "exec", "--on", machine, "-i", "--", "sh", "-s")
	cmd.Stdin = strings.NewReader(script)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return machineProcProbe{Bins: map[string]binMeta{}, Procs: map[int]procMeta{}}
	}
	return parseProbeOutput(stdout.String(), time.Now().Unix())
}
