package fleet

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// CheckAgentsOptions controls how deeply CheckRunningAgentsWithOptions inspects live agent processes.
type CheckAgentsOptions struct {
	// IncludeResumeInfo probes per-PID environment profiles and open session FDs
	// (needed for `liv agent restart`, `liv update harnesses --check`, and `--json`).
	// When false, skips env/FD scanning so `liv agent ls` runs much faster.
	IncludeResumeInfo bool
	// UseProbeCache allows serving per-machine binary/PID staleness from the local
	// probe cache while keeping live terminal state from `hc connect` `events.subscribe` (~21ms).
	// When any active machine has no cached entry at all (cold start), falls back to live probing.
	UseProbeCache bool
	// CacheRefreshTTL controls when a cached probe triggers OnStaleCache for async revalidation.
	CacheRefreshTTL time.Duration
	// OnStaleCache is invoked (at most once) when UseProbeCache served cached data that is
	// older than CacheRefreshTTL or missed a newly started PID, so the caller can kick off
	// a non-blocking background refresh.
	OnStaleCache func()
}

// hcConnectFetchTerminals fetches terminals over a single `hc connect` JSON-RPC session
// using the requested method ("events.subscribe" for the ~21ms in-memory snapshot, or
// "terminal.list" for a synchronous RPC poll).
func hcConnectFetchTerminals(ctx context.Context, hcBin, method string) ([]*hcGetOut, error) {
	rpcCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	cmd := exec.CommandContext(rpcCtx, hcBin, "connect")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	defer func() {
		_ = stdin.Close()
		cancel()
		_ = cmd.Wait()
	}()

	payload := fmt.Sprintf(
		"{\"jsonrpc\":\"2.0\",\"id\":1,\"method\":\"hello\",\"params\":{\"client\":{\"name\":\"livery\",\"version\":\"0.1\"}}}\n"+
			"{\"jsonrpc\":\"2.0\",\"id\":2,\"method\":%q,\"params\":{}}\n",
		method,
	)
	if _, err := io.WriteString(stdin, payload); err != nil {
		return nil, err
	}

	dec := json.NewDecoder(stdout)
	for {
		var env struct {
			ID     *int            `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := dec.Decode(&env); err != nil {
			return nil, err
		}
		if env.ID == nil || *env.ID != 2 {
			continue
		}
		if env.Error != nil {
			return nil, fmt.Errorf("hc %s rpc error %d: %s", method, env.Error.Code, env.Error.Message)
		}
		var listRes struct {
			Terminals []*hcGetOut `json:"terminals"`
		}
		if err := json.Unmarshal(env.Result, &listRes); err != nil {
			return nil, err
		}
		return listRes.Terminals, nil
	}
}

// hcListTerminalsFull fetches all terminals with full metadata (including foreground PID,
// argv, status, labels, title). Uses `events.subscribe` first (~21ms from herdr-core's
// live push-synced in-memory snapshot), falling back to `terminal.list` on older hc.
func hcListTerminalsFull(ctx context.Context, hcBin string) ([]*hcGetOut, error) {
	if terms, err := hcConnectFetchTerminals(ctx, hcBin, "events.subscribe"); err == nil {
		return terms, nil
	}
	return hcConnectFetchTerminals(ctx, hcBin, "terminal.list")
}

// hcListTerminalsFallback is used if `hc connect` is unavailable on an older hc binary.
func hcListTerminalsFallback(ctx context.Context, hcBin string) ([]*hcGetOut, error) {
	out, err := exec.CommandContext(ctx, hcBin, "ls", "--json").Output()
	if err != nil {
		return nil, err
	}
	var list hcListOut
	if err := json.Unmarshal(out, &list); err != nil {
		return nil, err
	}
	var addrs []string
	for _, t := range list.Terminals {
		if t.State != "live" {
			continue
		}
		if mapHerdrAgentToHarness(t.Agent, "", nil) == "" {
			continue
		}
		addrs = append(addrs, t.Address)
	}
	if len(addrs) == 0 {
		return nil, nil
	}
	details := make([]*hcGetOut, len(addrs))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 16)
	for i, addr := range addrs {
		wg.Add(1)
		go func(idx int, a string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			g, _ := hcGetTerminal(ctx, hcBin, a)
			details[idx] = g
		}(i, addr)
	}
	wg.Wait()
	var res []*hcGetOut
	for _, g := range details {
		if g != nil {
			res = append(res, g)
		}
	}
	return res, nil
}

// extractSemverFromBinRealpath extracts an explicit semver directly from a versioned
// binary installation path (e.g. `.../claude/versions/2.1.336` or
// `.../.codex/packages/standalone/releases/0.174.0-aarch64-apple-darwin/bin/codex`)
// so we avoid spawning `<harness> --version` unnecessarily.
var binRealpathSemverRe = regexp.MustCompile(`/(?:versions|releases)/v?(\d+\.\d+\.\d+)(?:[-+/]|$)`)

func extractSemverFromBinRealpath(real string) string {
	m := binRealpathSemverRe.FindStringSubmatch(real)
	if len(m) == 2 {
		return m[1]
	}
	return ""
}

func binVerCachePath() string {
	if xdg := strings.TrimSpace(os.Getenv("XDG_CACHE_HOME")); xdg != "" {
		return filepath.Join(xdg, "livery", "bin-ver-cache.tsv")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".cache", "livery", "bin-ver-cache.tsv")
}

func binVerCacheKey(path, real string, mtime int64) string {
	return path + "\t" + real + "\t" + strconv.FormatInt(mtime, 10)
}

func loadBinVerCache() map[string]string {
	out := map[string]string{}
	b, err := os.ReadFile(binVerCachePath())
	if err != nil {
		return out
	}
	for _, ln := range strings.Split(string(b), "\n") {
		parts := strings.SplitN(ln, "\t", 4)
		if len(parts) == 4 && parts[3] != "" {
			out[parts[0]+"\t"+parts[1]+"\t"+parts[2]] = parts[3]
		}
	}
	return out
}

func saveBinVerCache(entries map[string]string) {
	p := binVerCachePath()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return
	}
	keys := make([]string, 0, len(entries))
	for k := range entries {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var buf strings.Builder
	for _, k := range keys {
		if v := strings.TrimSpace(entries[k]); v != "" {
			buf.WriteString(k)
			buf.WriteByte('\t')
			buf.WriteString(v)
			buf.WriteByte('\n')
		}
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".bin-ver-*.tsv")
	if err != nil {
		return
	}
	tmpName := tmp.Name()
	if _, err := tmp.WriteString(buf.String()); err != nil {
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

func normalizeProbeHarnesses(harnesses []string) []string {
	if harnesses == nil {
		return []string{"claude", "codex", "agy", "opencode"}
	}
	if len(harnesses) == 0 {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, h := range harnesses {
		switch h {
		case "claude", "codex", "agy", "opencode":
			if !seen[h] {
				seen[h] = true
				out = append(out, h)
			}
		}
	}
	sort.Strings(out)
	return out
}

func isShellNameGo(s string) bool {
	b := filepath.Base(strings.TrimSpace(s))
	switch b {
	case "sh", "bash", "dash", "zsh", "fish", "ksh", "ash", "csh", "tcsh":
		return true
	}
	return false
}

func looksLikeHarnessProc(s string) bool {
	low := strings.ToLower(s)
	return strings.Contains(low, "claude") ||
		strings.Contains(low, "codex") ||
		strings.Contains(low, "agy") ||
		strings.Contains(low, "opencode") ||
		strings.Contains(low, "antigravity")
}

func isHarnessExecutablePath(p string) bool {
	if !looksLikeHarnessProc(p) {
		return false
	}
	low := strings.ToLower(p)
	for _, bad := range []string{".dylib", ".so", ".node", ".sqlite", ".db", ".lock", ".shm", ".wal"} {
		if strings.HasSuffix(low, bad) || strings.Contains(low, ".sqlite-") {
			return false
		}
	}
	return true
}

func extractProfileFromKVs(kvs []string) string {
	gw := false
	for _, kv := range kvs {
		switch {
		case strings.HasPrefix(kv, "CLAUDE_CONFIG_DIR=") && strings.Contains(kv, "/homes/claude/"):
			if _, rest, ok := strings.Cut(kv, "/homes/claude/"); ok {
				id := strings.SplitN(rest, "/", 2)[0]
				if p := strings.TrimPrefix(id, "claude-"); p != "" {
					return p
				}
			}
		case strings.HasPrefix(kv, "CODEX_HOME=") && strings.Contains(kv, "/homes/codex/"):
			if _, rest, ok := strings.Cut(kv, "/homes/codex/"); ok {
				id := strings.SplitN(rest, "/", 2)[0]
				if p := strings.TrimPrefix(id, "codex-"); p != "" {
					return p
				}
			}
		case strings.HasPrefix(kv, "OPENCODE_CONFIG_DIR=") && strings.Contains(kv, "/homes/opencode/"):
			if _, rest, ok := strings.Cut(kv, "/homes/opencode/"); ok {
				id := strings.SplitN(rest, "/", 2)[0]
				if p := strings.TrimPrefix(id, "opencode-"); p != "" {
					return p
				}
			}
		case strings.HasPrefix(kv, "ANTHROPIC_BASE_URL=http"):
			gw = true
		}
	}
	if gw {
		return "gateway"
	}
	return ""
}

var (
	fdAgySessRe   = regexp.MustCompile(`antigravity-cli/(?:conversations|brain)/([0-9a-fA-F-]{32,36})(?:\.db|/|$)`)
	fdCodexSessRe = regexp.MustCompile(`rollout-.*([0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12})\.jsonl$`)
)

func extractSessionIDFromOpenPath(p string) string {
	if strings.Contains(p, "antigravity-cli/") {
		if m := fdAgySessRe.FindStringSubmatch(p); len(m) == 2 {
			return m[1]
		}
	}
	if strings.Contains(p, "rollout-") && strings.HasSuffix(p, ".jsonl") {
		if m := fdCodexSessRe.FindStringSubmatch(p); len(m) == 2 {
			return m[1]
		}
	}
	return ""
}

func findClaudeSessionLocal(home string, pid int) string {
	if pid <= 0 || home == "" {
		return ""
	}
	pidFile := strconv.Itoa(pid) + ".json"
	cands := []string{filepath.Join(home, ".claude", "sessions", pidFile)}
	if matches, err := filepath.Glob(filepath.Join(home, ".local", "share", "livery", "homes", "claude", "*", "sessions", pidFile)); err == nil {
		cands = append(cands, matches...)
	}
	for _, sf := range cands {
		b, err := os.ReadFile(sf)
		if err != nil {
			continue
		}
		var doc struct {
			SessionID string `json:"sessionId"`
		}
		if json.Unmarshal(b, &doc) == nil && strings.TrimSpace(doc.SessionID) != "" {
			return strings.TrimSpace(doc.SessionID)
		}
	}
	return ""
}

func findRealLocalBinary(name, home string) string {
	dirs := []string{
		filepath.Join(home, ".local", "bin"),
		filepath.Join(home, ".opencode", "bin"),
		filepath.Join(home, ".claude", "local"),
		filepath.Join(home, ".codex", "packages", "standalone", "current", "bin"),
		"/opt/homebrew/bin",
		"/usr/local/bin",
	}
	if envPath := os.Getenv("PATH"); envPath != "" {
		dirs = append(dirs, filepath.SplitList(envPath)...)
	}
	seen := map[string]bool{}
	for _, d := range dirs {
		if d == "" || seen[d] {
			continue
		}
		seen[d] = true
		p := filepath.Join(d, name)
		st, err := os.Stat(p)
		if err != nil || st.IsDir() || st.Mode().Perm()&0o111 == 0 {
			continue
		}
		// Skip livery wrapper shims if any remain on PATH
		f, err := os.Open(p)
		if err != nil {
			continue
		}
		var head [256]byte
		n, _ := f.Read(head[:])
		_ = f.Close()
		if bytes.Contains(head[:n], []byte("Managed by livery")) {
			continue
		}
		return p
	}
	return ""
}

func probeLocalBins(ctx context.Context, harnesses []string) map[string]binMeta {
	home, _ := os.UserHomeDir()
	cache := loadBinVerCache()
	out := map[string]binMeta{}

	type needVer struct {
		h    string
		path string
		real string
		mt   int64
	}
	var misses []needVer

	for _, h := range normalizeProbeHarnesses(harnesses) {
		p := findRealLocalBinary(h, home)
		if p == "" {
			continue
		}
		real, err := filepath.EvalSymlinks(p)
		if err != nil || real == "" {
			real = p
		}
		var mt int64
		if st, err := os.Stat(p); err == nil {
			mt = st.ModTime().Unix()
		}
		ver := extractSemverFromBinRealpath(real)
		if ver == "" {
			ver = cache[binVerCacheKey(p, real, mt)]
		}
		if ver != "" {
			out[h] = binMeta{Path: p, Real: real, Mtime: mt, Version: ver}
		} else {
			misses = append(misses, needVer{h: h, path: p, real: real, mt: mt})
		}
	}

	if len(misses) > 0 {
		var mu sync.Mutex
		var wg sync.WaitGroup
		cacheDirty := false
		for _, m := range misses {
			wg.Add(1)
			go func(nv needVer) {
				defer wg.Done()
				b, _ := exec.CommandContext(ctx, nv.path, "--version").CombinedOutput()
				firstLine := strings.SplitN(strings.TrimSpace(string(b)), "\n", 2)[0]
				ver := ExtractSemver(firstLine)
				mu.Lock()
				out[nv.h] = binMeta{Path: nv.path, Real: nv.real, Mtime: nv.mt, Version: ver}
				if ver != "" {
					cache[binVerCacheKey(nv.path, nv.real, nv.mt)] = ver
					cacheDirty = true
				}
				mu.Unlock()
			}(m)
		}
		wg.Wait()
		if cacheDirty {
			saveBinVerCache(cache)
		}
	}
	return out
}

// parseLsofFpn parses `lsof -n -P -a -p <csv> [-d txt] -Fpn` output grouped by PID.
func parseLsofFpn(out string, matchFn func(path string) string) map[int]string {
	res := map[int]string{}
	curPID := 0
	for _, ln := range strings.Split(out, "\n") {
		if len(ln) < 2 {
			continue
		}
		switch ln[0] {
		case 'p':
			curPID, _ = strconv.Atoi(strings.TrimSpace(ln[1:]))
		case 'n':
			if curPID <= 0 {
				continue
			}
			if _, exists := res[curPID]; exists {
				continue
			}
			if v := matchFn(strings.TrimSpace(ln[1:])); v != "" {
				res[curPID] = v
			}
		}
	}
	return res
}

type psRow struct {
	pid   int
	ppid  int
	etime string
	comm  string
}

func parsePSRows(out string) map[int]psRow {
	rows := map[int]psRow{}
	for _, ln := range strings.Split(out, "\n") {
		ln = strings.TrimSpace(ln)
		if ln == "" {
			continue
		}
		// Fields: pid ppid etime comm (comm may contain spaces/paths)
		f1 := strings.IndexAny(ln, " \t")
		if f1 <= 0 {
			continue
		}
		pid, err := strconv.Atoi(ln[:f1])
		if err != nil || pid <= 0 {
			continue
		}
		rest := strings.TrimLeft(ln[f1:], " \t")
		f2 := strings.IndexAny(rest, " \t")
		if f2 <= 0 {
			continue
		}
		ppid, _ := strconv.Atoi(rest[:f2])
		rest = strings.TrimLeft(rest[f2:], " \t")
		f3 := strings.IndexAny(rest, " \t")
		if f3 <= 0 {
			continue
		}
		etime := rest[:f3]
		comm := strings.TrimSpace(rest[f3:])
		rows[pid] = psRow{pid: pid, ppid: ppid, etime: etime, comm: comm}
	}
	return rows
}

func findHarnessChildInTree(cur int, depth int, children map[int][]psRow) int {
	if depth >= 4 {
		return 0
	}
	for _, k := range children[cur] {
		if looksLikeHarnessProc(k.comm) && !isShellNameGo(k.comm) {
			return k.pid
		}
		if isShellNameGo(k.comm) {
			if found := findHarnessChildInTree(k.pid, depth+1, children); found > 0 {
				return found
			}
		}
	}
	return 0
}

func joinPIDsCSV(pids []int) string {
	seen := map[int]bool{}
	var parts []string
	for _, p := range pids {
		if p > 0 && !seen[p] {
			seen[p] = true
			parts = append(parts, strconv.Itoa(p))
		}
	}
	return strings.Join(parts, ",")
}

// probeLocalProcs runs a fast native-Go probe on the local host (no `sh -s` fork,
// batched ps/lsof on macOS, direct /proc reads on Linux).
func probeLocalProcs(ctx context.Context, pids []int, harnesses []string, includeResume bool) machineProcProbe {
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

	pidCSV := joinPIDsCSV(pids)
	if pidCSV == "" {
		binWG.Wait()
		return res
	}

	nowEpoch := time.Now().Unix()
	home, _ := os.UserHomeDir()

	if runtime.GOOS == "darwin" {
		// Step 1: Run batched ps AND batched lsof -d txt in parallel
		var psRows map[int]psRow
		var txtByPID map[int]string
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			out, _ := exec.CommandContext(ctx, "ps", "-o", "pid=,ppid=,etime=,comm=", "-p", pidCSV).Output()
			psRows = parsePSRows(string(out))
		}()
		go func() {
			defer wg.Done()
			out, _ := exec.CommandContext(ctx, "lsof", "-n", "-P", "-a", "-p", pidCSV, "-d", "txt", "-Fpn").Output()
			txtByPID = parseLsofFpn(string(out), func(p string) string {
				if isHarnessExecutablePath(p) {
					return p
				}
				return ""
			})
		}()
		wg.Wait()

		// Step 2: Only if any target PID is a shell wrapper, scan full process table once to locate child harness PID
		var shellPIDs []int
		for _, pid := range pids {
			if row, ok := psRows[pid]; ok && isShellNameGo(row.comm) {
				shellPIDs = append(shellPIDs, pid)
			}
		}
		realPIDByOrig := map[int]int{}
		for _, pid := range pids {
			realPIDByOrig[pid] = pid
		}
		var resolvedChildren []int
		if len(shellPIDs) > 0 {
			allOut, _ := exec.CommandContext(ctx, "ps", "-o", "pid=,ppid=,etime=,comm=", "-ax").Output()
			allRows := parsePSRows(string(allOut))
			children := map[int][]psRow{}
			for _, r := range allRows {
				children[r.ppid] = append(children[r.ppid], r)
			}
			for _, sp := range shellPIDs {
				if child := findHarnessChildInTree(sp, 0, children); child > 0 {
					realPIDByOrig[sp] = child
					resolvedChildren = append(resolvedChildren, child)
					if cr, ok := allRows[child]; ok {
						psRows[child] = cr
					}
				}
			}
			if childCSV := joinPIDsCSV(resolvedChildren); childCSV != "" {
				var cwg sync.WaitGroup
				var childArgvOut []byte
				var childTxt map[int]string
				if includeResume {
					cwg.Add(1)
					go func() {
						defer cwg.Done()
						childArgvOut, _ = exec.CommandContext(ctx, "ps", "-o", "pid=,args=", "-p", childCSV).Output()
					}()
				}
				cwg.Add(1)
				go func() {
					defer cwg.Done()
					out, _ := exec.CommandContext(ctx, "lsof", "-n", "-P", "-a", "-p", childCSV, "-d", "txt", "-Fpn").Output()
					childTxt = parseLsofFpn(string(out), func(p string) string {
						if isHarnessExecutablePath(p) {
							return p
						}
						return ""
					})
				}()
				cwg.Wait()
				for k, v := range childTxt {
					txtByPID[k] = v
				}
				childArgvByPID := map[int][]string{}
				for _, ln := range strings.Split(string(childArgvOut), "\n") {
					ln = strings.TrimSpace(ln)
					if idx := strings.IndexAny(ln, " \t"); idx > 0 {
						if p, err := strconv.Atoi(ln[:idx]); err == nil && p > 0 {
							if fields := strings.Fields(ln[idx+1:]); len(fields) > 0 {
								childArgvByPID[p] = fields
							}
						}
					}
				}
				for orig, rpid := range realPIDByOrig {
					if rpid != orig {
						pm := res.Procs[orig]
						pm.RealPID = rpid
						pm.Argv = childArgvByPID[rpid]
						res.Procs[orig] = pm
					}
				}
			}
		}

		// Populate Exe and Start time for every PID
		var allRealPIDs []int
		for _, pid := range pids {
			rpid := realPIDByOrig[pid]
			allRealPIDs = append(allRealPIDs, rpid)
			pm := res.Procs[pid]
			pm.Exe = txtByPID[rpid]
			if row, ok := psRows[rpid]; ok {
				age := parsePSEtime(row.etime)
				pm.AgeS = age
				pm.Start = nowEpoch - age
			}
			res.Procs[pid] = pm
		}

		// Step 3 (optional): batched env profile + session IDs only when resume info is requested
		if includeResume && len(allRealPIDs) > 0 {
			sessByRPID := map[int]string{}
			var needLsofSess []int
			for _, rpid := range allRealPIDs {
				if s := findClaudeSessionLocal(home, rpid); s != "" {
					sessByRPID[rpid] = s
				} else {
					needLsofSess = append(needLsofSess, rpid)
				}
			}
			profByRPID := map[int]string{}
			var rwg sync.WaitGroup
			if rpidCSV := joinPIDsCSV(allRealPIDs); rpidCSV != "" {
				rwg.Add(1)
				go func() {
					defer rwg.Done()
					out, _ := exec.CommandContext(ctx, "ps", "eww", "-o", "pid=,command=", "-p", rpidCSV).Output()
					for _, ln := range strings.Split(string(out), "\n") {
						ln = strings.TrimSpace(ln)
						if idx := strings.IndexAny(ln, " \t"); idx > 0 {
							if p, err := strconv.Atoi(ln[:idx]); err == nil && p > 0 {
								if prof := extractProfileFromKVs(strings.Fields(ln[idx+1:])); prof != "" {
									profByRPID[p] = prof
								}
							}
						}
					}
				}()
			}
			if needCSV := joinPIDsCSV(needLsofSess); needCSV != "" {
				rwg.Add(1)
				go func() {
					defer rwg.Done()
					out, _ := exec.CommandContext(ctx, "lsof", "-n", "-P", "-a", "-p", needCSV, "-Fpn").Output()
					for p, s := range parseLsofFpn(string(out), extractSessionIDFromOpenPath) {
						sessByRPID[p] = s
					}
				}()
			}
			rwg.Wait()
			for _, pid := range pids {
				rpid := realPIDByOrig[pid]
				pm := res.Procs[pid]
				if prof := profByRPID[rpid]; prof != "" {
					pm.Profile = prof
				}
				if sess := sessByRPID[rpid]; sess != "" {
					pm.SessionID = sess
				}
				res.Procs[pid] = pm
			}
		}
		binWG.Wait()
		return res
	}

	// Native Linux local probe (pure /proc reads + one batched ps for etimes)
	realPIDByOrig := map[int]int{}
	var allRealPIDs []int
	for _, pid := range pids {
		rpid := pid
		exe, _ := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid))
		if isShellNameGo(exe) {
			if child := findHarnessChildLinuxGo(pid, 0); child > 0 {
				rpid = child
				exe, _ = os.Readlink(fmt.Sprintf("/proc/%d/exe", rpid))
				pm := res.Procs[pid]
				pm.RealPID = rpid
				if raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", rpid)); err == nil {
					for _, seg := range bytes.Split(raw, []byte{0}) {
						if len(seg) > 0 {
							pm.Argv = append(pm.Argv, string(seg))
						}
					}
				}
				res.Procs[pid] = pm
			}
		}
		realPIDByOrig[pid] = rpid
		allRealPIDs = append(allRealPIDs, rpid)
		pm := res.Procs[pid]
		pm.Exe = exe
		res.Procs[pid] = pm
	}
	if rpidCSV := joinPIDsCSV(allRealPIDs); rpidCSV != "" {
		out, _ := exec.CommandContext(ctx, "ps", "-o", "pid=,etimes=", "-p", rpidCSV).Output()
		ageByPID := map[int]int64{}
		for _, ln := range strings.Split(string(out), "\n") {
			fields := strings.Fields(ln)
			if len(fields) >= 2 {
				p, _ := strconv.Atoi(fields[0])
				age, _ := strconv.ParseInt(fields[1], 10, 64)
				if p > 0 {
					ageByPID[p] = age
				}
			}
		}
		for _, pid := range pids {
			rpid := realPIDByOrig[pid]
			pm := res.Procs[pid]
			if age, ok := ageByPID[rpid]; ok {
				pm.AgeS = age
				pm.Start = nowEpoch - age
			}
			res.Procs[pid] = pm
		}
	}
	if includeResume {
		for _, pid := range pids {
			rpid := realPIDByOrig[pid]
			pm := res.Procs[pid]
			if raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/environ", rpid)); err == nil {
				var kvs []string
				for _, seg := range bytes.Split(raw, []byte{0}) {
					if len(seg) > 0 {
						kvs = append(kvs, string(seg))
					}
				}
				if prof := extractProfileFromKVs(kvs); prof != "" {
					pm.Profile = prof
				}
			}
			sess := findClaudeSessionLocal(home, rpid)
			if sess == "" {
				if entries, err := os.ReadDir(fmt.Sprintf("/proc/%d/fd", rpid)); err == nil {
					for _, e := range entries {
						if target, err := os.Readlink(fmt.Sprintf("/proc/%d/fd/%s", rpid, e.Name())); err == nil {
							if s := extractSessionIDFromOpenPath(target); s != "" {
								sess = s
								break
							}
						}
					}
				}
			}
			if sess != "" {
				pm.SessionID = sess
			}
			res.Procs[pid] = pm
		}
	}
	binWG.Wait()
	return res
}

func findHarnessChildLinuxGo(cur int, depth int) int {
	if depth >= 4 {
		return 0
	}
	out, err := exec.Command("ps", "-o", "pid=", "--ppid", strconv.Itoa(cur)).Output()
	if err != nil {
		return 0
	}
	for _, f := range strings.Fields(string(out)) {
		k, _ := strconv.Atoi(f)
		if k <= 0 {
			continue
		}
		kexe, _ := os.Readlink(fmt.Sprintf("/proc/%d/exe", k))
		kcommB, _ := os.ReadFile(fmt.Sprintf("/proc/%d/comm", k))
		kcomm := strings.TrimSpace(string(kcommB))
		if looksLikeHarnessProc(kexe+" "+kcomm) && !isShellNameGo(kexe) && !isShellNameGo(kcomm) {
			return k
		}
		if isShellNameGo(kexe) || isShellNameGo(kcomm) {
			if found := findHarnessChildLinuxGo(k, depth+1); found > 0 {
				return found
			}
		}
	}
	return 0
}

// probeMachineProcs probes installed harness binaries and running agent PIDs on either the
// local host (native Go) or a remote Herdr machine (optimized single `hc exec` script).
func probeMachineProcs(ctx context.Context, hcBin, machine string, pids []int, harnesses []string, includeResume bool) machineProcProbe {
	if machine == "" {
		return probeLocalProcs(ctx, pids, harnesses, includeResume)
	}
	return probeRemoteProcs(ctx, hcBin, machine, pids, harnesses, includeResume)
}

func buildRemoteProbeScript(pids []int, harnesses []string, includeResume bool) string {
	var pidStrs []string
	for _, p := range pids {
		if p > 0 {
			pidStrs = append(pidStrs, strconv.Itoa(p))
		}
	}
	pidList := strings.Join(pidStrs, " ")
	pidCSV := strings.Join(pidStrs, ",")
	harnessList := strings.Join(normalizeProbeHarnesses(harnesses), " ")
	resumeFlag := "0"
	if includeResume {
		resumeFlag = "1"
	}

	return fmt.Sprintf(`set -u
export PATH="$HOME/.local/bin:$HOME/.opencode/bin:$HOME/.claude/local:$HOME/.codex/packages/standalone/current/bin:/opt/homebrew/bin:/usr/local/bin:$PATH"
OS=$(uname -s | tr '[:upper:]' '[:lower:]')
NOW=$(date +%%s)
printf 'NOW=%%s\n' "$NOW"
CACHE_DIR="${XDG_CACHE_HOME:-$HOME/.cache}/livery"
CACHE_FILE="$CACHE_DIR/bin-ver-cache.tsv"
RESUME=%s
find_real() {
  n="$1"
  IFS=:
  for d in $PATH; do
    [ -n "$d" ] || continue
    p="$d/$n"
    if [ -f "$p" ] && [ -x "$p" ]; then
      if ! head -c 256 "$p" 2>/dev/null | grep -q "Managed by livery"; then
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
ver_from_real() {
  case "$1" in
    */versions/*) s=${1##*/versions/} ;;
    */releases/*) s=${1##*/releases/} ;;
    *) return 0 ;;
  esac
  s=${s#v}
  s=${s%%%%/*}
  s=${s%%%%-*}
  s=${s%%%%+*}
  case "$s" in
    *[!0-9.]*|""|*..*|.*|*.) ;;
    *.*.*) printf '%%s\n' "$s" ;;
  esac
}
cache_lookup() {
  [ -r "$CACHE_FILE" ] || return 1
  awk -F'\t' -v p="$1" -v r="$2" -v m="$3" '$1==p && $2==r && $3==m && $4!="" { print $4; exit }' "$CACHE_FILE" 2>/dev/null
}
cache_store() {
  mkdir -p "$CACHE_DIR" 2>/dev/null || return 0
  if [ -r "$CACHE_FILE" ]; then
    awk -F'\t' -v p="$1" '$1!=p' "$CACHE_FILE" 2>/dev/null > "$CACHE_FILE.tmp.$$" || true
  else
    : > "$CACHE_FILE.tmp.$$"
  fi
  printf '%%s\t%%s\t%%s\t%%s\n' "$1" "$2" "$3" "$4" >> "$CACHE_FILE.tmp.$$" 2>/dev/null && mv -f "$CACHE_FILE.tmp.$$" "$CACHE_FILE" 2>/dev/null || rm -f "$CACHE_FILE.tmp.$$"
}
MISS_TMP=""
for h in %s; do
  if B=$(find_real "$h"); then
    R=$(resolve_link "$B")
    M=$(file_mtime "$B")
    V=$(ver_from_real "$R")
    if [ -z "$V" ]; then
      V=$(cache_lookup "$B" "$R" "$M" || true)
    fi
    if [ -n "$V" ]; then
      printf 'BIN|%%s|%%s|%%s|%%s|%%s\n' "$h" "$B" "$R" "$M" "$V"
    else
      if [ -z "$MISS_TMP" ]; then
        MISS_TMP=$(mktemp -d "${TMPDIR:-/tmp}/livbin.XXXXXX" 2>/dev/null || printf '/tmp/livbin.$$')
        mkdir -p "$MISS_TMP" 2>/dev/null || true
      fi
      (
        V=$("$B" --version 2>&1 | head -n 1 | tr -d '\t\r' || true)
        printf 'BIN|%%s|%%s|%%s|%%s|%%s\n' "$h" "$B" "$R" "$M" "$V" > "$MISS_TMP/$h.out"
        [ -n "$V" ] && printf '%%s\t%%s\t%%s\t%%s\n' "$B" "$R" "$M" "$V" > "$MISS_TMP/$h.cache"
      ) &
    fi
  fi
done
if [ -n "$MISS_TMP" ]; then
  wait
  for f in "$MISS_TMP"/*.out; do
    [ -r "$f" ] && cat "$f"
  done
  for f in "$MISS_TMP"/*.cache; do
    if [ -r "$f" ]; then
      IFS=$(printf '\t') read -r cb cr cm cv < "$f" || true
      unset IFS
      [ -n "$cb" ] && [ -n "$cv" ] && cache_store "$cb" "$cr" "$cm" "$cv"
    fi
  done
  rm -rf "$MISS_TMP" 2>/dev/null || true
fi
find_claude_session() {
  pid="$1"
  for sf in "$HOME/.claude/sessions/$pid.json" "$HOME"/.local/share/livery/homes/claude/*/sessions/"$pid.json"; do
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
    exe_paths=""
    for pid in %s; do
      exe_paths="$exe_paths /proc/$pid/exe"
    done
    # 1. Batch-resolve all /proc/<pid>/exe symlinks in one ls -l invocation
    raw_exes=$(ls -l $exe_paths 2>/dev/null | awk '{
      idx = index($0, " -> ");
      if (idx <= 0) next;
      pre = substr($0, 1, idx - 1);
      exe = substr($0, idx + 4);
      sub(/.*\/proc\//, "", pre);
      sub(/\/exe$/, "", pre);
      print pre "|" exe;
    }' || true)
    shell_pids=""
    non_shell_pairs=""
    while IFS='|' read -r ep eexe; do
      [ -n "$ep" ] || continue
      if is_shell_name "$eexe"; then
        shell_pids="$shell_pids $ep"
      else
        printf 'EXE|%%s|%%s|%%s\n' "$ep" "$ep" "$eexe"
        non_shell_pairs="$non_shell_pairs $ep:$ep"
      fi
    done <<EOF_EXES
$raw_exes
EOF_EXES
    all_pairs="$non_shell_pairs"
    if [ -n "$shell_pids" ]; then
      # 2a. Resolve ALL shell-wrapped PIDs AND gather etimes in ONE ps pass
      ps_out=$(ps -eo pid=,ppid=,etimes=,comm=,args= 2>/dev/null | awk -v targets="$shell_pids" -v allp="%s" '
        function is_sh(c) { return c ~ /^(sh|bash|dash|zsh|fish|ksh|ash|csh|tcsh)$/ }
        function is_h(s)  { return tolower(s) ~ /(claude|codex|agy|opencode|antigravity)/ }
        function walk(cur, depth,   i, n, arr, k, r) {
          if (depth >= 4 || !(cur in kids)) return ""
          n = split(kids[cur], arr, " ")
          for (i = 1; i <= n; i++) {
            k = arr[i]
            if ((is_h(comm[k]) || is_h(args[k])) && !is_sh(comm[k])) return k
            if (is_sh(comm[k])) {
              r = walk(k, depth + 1)
              if (r != "") return r
            }
          }
          return ""
        }
        {
          pid = $1; ppid = $2; et = $3; c = $4;
          comm[pid] = c;
          etime[pid] = et;
          args[pid] = $0;
          kids[ppid] = (ppid in kids ? kids[ppid] " " pid : pid);
        }
        END {
          n = split(allp, ap, " ")
          for (i = 1; i <= n; i++) want[ap[i]] = 1
          m = split(targets, t, " ")
          for (i = 1; i <= m; i++) {
            if (t[i] == "") continue
            r = walk(t[i], 0)
            if (r != "") {
              print "RES|" t[i] "|" r
              want[r] = 1
            } else {
              print "RES|" t[i] "|" t[i]
            }
          }
          for (p in want) {
            if (p in etime) print "AGE|" p "|" etime[p]
          }
        }' || true)
      while IFS='|' read -r tag a b; do
        case "$tag" in
          RES)
            orig="$a"; rpid="$b"
            rexe=$(readlink "/proc/$rpid/exe" 2>/dev/null || true)
            if [ "$rpid" != "$orig" ]; then
              printf 'REALPID|%%s|%%s\n' "$orig" "$rpid"
              if [ "$RESUME" = "1" ] && [ -r "/proc/$rpid/cmdline" ]; then
                ab64=$(base64 < "/proc/$rpid/cmdline" 2>/dev/null | tr -d '\n' || true)
                [ -n "$ab64" ] && printf 'ARGVB64|%%s|%%s\n' "$orig" "$ab64"
              fi
            fi
            printf 'EXE|%%s|%%s|%%s\n' "$orig" "$rpid" "$rexe"
            all_pairs="$all_pairs $orig:$rpid"
            ;;
          AGE)
            printf 'AGE|%%s|%%s\n' "$a" "$b"
            ;;
        esac
      done <<EOF_PS
$ps_out
EOF_PS
    else
      # 2b. Zero ps calls: compute exact process age directly from /proc/uptime + /proc/<pid>/stat
      clk=$(getconf CLK_TCK 2>/dev/null || echo 100)
      stat_files=""
      for pid in %s; do
        [ -r "/proc/$pid/stat" ] && stat_files="$stat_files /proc/$pid/stat"
      done
      if [ -n "$stat_files" ] && [ -r /proc/uptime ]; then
        awk -v clk="$clk" '
          NR == FNR { up = $1; next }
          {
            n = length($0); pos = 0;
            for (i = n; i >= 1; i--) if (substr($0, i, 1) == ")") { pos = i; break }
            if (pos > 0) {
              pid = $1;
              split(substr($0, pos + 2), f, " ");
              a = int(up - (f[20] / clk));
              if (a < 0) a = 0;
              print "AGE|" pid "|" a;
            }
          }' /proc/uptime $stat_files 2>/dev/null || true
      fi
    fi
    if [ "$RESUME" = "1" ]; then
      for pair in $all_pairs; do
        pid=${pair%%%%:*}
        rpid=${pair#*:}
        if [ -r "/proc/$rpid/environ" ]; then
          prof=$(tr '\0' '\n' < "/proc/$rpid/environ" 2>/dev/null | extract_profile_from_kv || true)
          [ -n "$prof" ] && printf 'PROF|%%s|%%s\n' "$pid" "$prof"
        fi
        sess=$(find_claude_session "$rpid" || true)
        if [ -z "$sess" ] && [ -d "/proc/$rpid/fd" ]; then
          sess=$(ls -l "/proc/$rpid/fd" 2>/dev/null | awk '{
            idx = index($0, " -> ");
            if (idx <= 0) next;
            p = substr($0, idx + 4);
            if (index(p, "antigravity-cli/conversations/") > 0 || index(p, "antigravity-cli/brain/") > 0) {
              s = p;
              sub(/.*antigravity-cli\/(conversations|brain)\//, "", s);
              sub(/(\.db.*|\/.*)$/, "", s);
              if (length(s) >= 32 && s ~ /^[0-9a-fA-F-]+$/) { print s; exit }
            }
            if (index(p, "rollout-") > 0 && p ~ /\.jsonl$/) {
              s = p;
              sub(/\.jsonl$/, "", s);
              if (length(s) >= 36) {
                u = substr(s, length(s)-35);
                if (u ~ /^[0-9a-fA-F-]+$/) { print u; exit }
              }
            }
          }' || true)
        fi
        [ -n "$sess" ] && printf 'SESS|%%s|%%s\n' "$pid" "$sess"
      done
    fi
  else
    # Remote macOS: batch ps and lsof across all PIDs instead of N sequential calls
    rpid_csv=""
    rpid_list=""
    for pid in %s; do
      rpid="$pid"
      pcomm=$(ps -o comm= -p "$pid" 2>/dev/null || true)
      if is_shell_name "$pcomm"; then
        if child=$(find_harness_child_mac "$pid" 0); then
          rpid="$child"
          printf 'REALPID|%%s|%%s\n' "$pid" "$rpid"
          if [ "$RESUME" = "1" ]; then
            cargs=$(ps -o args= -p "$rpid" 2>/dev/null || true)
            [ -n "$cargs" ] && printf 'ARGVS|%%s|%%s\n' "$pid" "$cargs"
          fi
        fi
      fi
      printf 'MAP|%%s|%%s\n' "$pid" "$rpid"
      if [ -n "$rpid_csv" ]; then rpid_csv="$rpid_csv,$rpid"; else rpid_csv="$rpid"; fi
      rpid_list="$rpid_list $rpid"
    done
    if [ -n "$rpid_csv" ]; then
      ps -o pid=,etime= -p "$rpid_csv" 2>/dev/null | while read -r pp et; do
        [ -n "$pp" ] && printf 'ETMAC|%%s|%%s\n' "$pp" "$et"
      done
      lsof -n -P -a -p "$rpid_csv" -d txt -Fpn 2>/dev/null | awk '
        /^p/ { pid = substr($0, 2); next }
        /^n/ {
          if (pid == "" || seen[pid]) next;
          p = substr($0, 2);
          if (p ~ /(claude|codex|agy|opencode)/ && p !~ /\.(dylib|so|node|sqlite|sqlite-shm|sqlite-wal|db|lock)$/) {
            seen[pid] = 1;
            print "EXER|" pid "|" p;
          }
        }' || true
      if [ "$RESUME" = "1" ]; then
        for rpid in $rpid_list; do
          sess=$(find_claude_session "$rpid" || true)
          [ -n "$sess" ] && printf 'SESSR|%%s|%%s\n' "$rpid" "$sess"
        done
        ps eww -o pid=,command= -p "$rpid_csv" 2>/dev/null | awk '{
          pid = $1;
          prof = ""; gw = 0;
          for (i = 2; i <= NF; i++) {
            kv = $i;
            if (index(kv, "CLAUDE_CONFIG_DIR=") == 1 && index(kv, "/homes/claude/") > 0) {
              s = kv; sub(/.*\/homes\/claude\//, "", s); sub(/\/.*/, "", s); sub(/^claude-/, "", s);
              if (s != "") { prof = s; break }
            } else if (index(kv, "CODEX_HOME=") == 1 && index(kv, "/homes/codex/") > 0) {
              s = kv; sub(/.*\/homes\/codex\//, "", s); sub(/\/.*/, "", s); sub(/^codex-/, "", s);
              if (s != "") { prof = s; break }
            } else if (index(kv, "OPENCODE_CONFIG_DIR=") == 1 && index(kv, "/homes/opencode/") > 0) {
              s = kv; sub(/.*\/homes\/opencode\//, "", s); sub(/\/.*/, "", s); sub(/^opencode-/, "", s);
              if (s != "") { prof = s; break }
            } else if (index(kv, "ANTHROPIC_BASE_URL=http") == 1) {
              gw = 1;
            }
          }
          if (prof != "") print "PROFR|" pid "|" prof;
          else if (gw) print "PROFR|" pid "|gateway";
        }' || true
        lsof -n -P -a -p "$rpid_csv" -Fpn 2>/dev/null | awk '
          /^p/ { pid = substr($0, 2); next }
          /^n/ {
            if (pid == "" || seen[pid]) next;
            p = substr($0, 2);
            if (index(p, "antigravity-cli/conversations/") > 0 || index(p, "antigravity-cli/brain/") > 0) {
              s = p;
              sub(/.*antigravity-cli\/(conversations|brain)\//, "", s);
              sub(/(\.db.*|\/.*)$/, "", s);
              if (length(s) >= 32 && s ~ /^[0-9a-fA-F-]+$/) { seen[pid] = 1; print "SESSR|" pid "|" s }
            } else if (index(p, "rollout-") > 0 && p ~ /\.jsonl$/) {
              s = p;
              sub(/\.jsonl$/, "", s);
              if (length(s) >= 36) {
                u = substr(s, length(s)-35);
                if (u ~ /^[0-9a-fA-F-]+$/) { seen[pid] = 1; print "SESSR|" pid "|" u }
              }
            }
          }' || true
      fi
    fi
  fi
fi
`, resumeFlag, harnessList, pidCSV, pidList, pidList, pidList, pidList)
}

func probeRemoteProcs(ctx context.Context, hcBin, machine string, pids []int, harnesses []string, includeResume bool) machineProcProbe {
	res := machineProcProbe{
		Bins:  map[string]binMeta{},
		Procs: map[int]procMeta{},
	}
	script := buildRemoteProbeScript(pids, harnesses, includeResume)
	cmd := exec.CommandContext(ctx, hcBin, "exec", "--on", machine, "-i", "--", "sh", "-s")
	cmd.Stdin = strings.NewReader(script)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return res
	}
	return parseProbeOutput(stdout.String(), time.Now().Unix())
}

func parseProbeOutput(out string, fallbackNow int64) machineProcProbe {
	res := machineProcProbe{
		Bins:  map[string]binMeta{},
		Procs: map[int]procMeta{},
	}
	nowEpoch := fallbackNow
	// rpid -> list of original PIDs mapped to it
	origByRPID := map[int][]int{}
	ageByRPID := map[int]int64{}
	exeByRPID := map[int]string{}
	profByRPID := map[int]string{}
	sessByRPID := map[int]string{}

	addOrigMap := func(orig, rpid int) {
		for _, existing := range origByRPID[rpid] {
			if existing == orig {
				return
			}
		}
		origByRPID[rpid] = append(origByRPID[rpid], orig)
	}

	for _, ln := range strings.Split(out, "\n") {
		ln = strings.TrimSpace(ln)
		if ln == "" {
			continue
		}
		switch {
		case strings.HasPrefix(ln, "NOW="):
			if n, err := strconv.ParseInt(strings.TrimPrefix(ln, "NOW="), 10, 64); err == nil && n > 0 {
				nowEpoch = n
			}
		case strings.HasPrefix(ln, "BIN|"):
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
		case strings.HasPrefix(ln, "REALPID|"):
			parts := strings.SplitN(ln, "|", 3)
			if len(parts) == 3 {
				pid, _ := strconv.Atoi(parts[1])
				rpid, _ := strconv.Atoi(parts[2])
				if pid > 0 && rpid > 0 {
					pm := res.Procs[pid]
					pm.RealPID = rpid
					res.Procs[pid] = pm
					addOrigMap(pid, rpid)
				}
			}
		case strings.HasPrefix(ln, "MAP|"):
			parts := strings.SplitN(ln, "|", 3)
			if len(parts) == 3 {
				pid, _ := strconv.Atoi(parts[1])
				rpid, _ := strconv.Atoi(parts[2])
				if pid > 0 && rpid > 0 {
					addOrigMap(pid, rpid)
				}
			}
		case strings.HasPrefix(ln, "ARGVB64|"):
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
		case strings.HasPrefix(ln, "ARGVS|"):
			parts := strings.SplitN(ln, "|", 3)
			if len(parts) == 3 {
				pid, _ := strconv.Atoi(parts[1])
				if fields := strings.Fields(parts[2]); len(fields) > 0 && pid > 0 {
					pm := res.Procs[pid]
					pm.Argv = fields
					res.Procs[pid] = pm
				}
			}
		case strings.HasPrefix(ln, "EXE|"):
			parts := strings.SplitN(ln, "|", 4)
			if len(parts) == 4 {
				pid, _ := strconv.Atoi(parts[1])
				rpid, _ := strconv.Atoi(parts[2])
				if pid > 0 {
					pm := res.Procs[pid]
					pm.Exe = parts[3]
					res.Procs[pid] = pm
					if rpid > 0 {
						addOrigMap(pid, rpid)
					} else {
						addOrigMap(pid, pid)
					}
				}
			}
		case strings.HasPrefix(ln, "EXER|"):
			parts := strings.SplitN(ln, "|", 3)
			if len(parts) == 3 {
				rpid, _ := strconv.Atoi(parts[1])
				if rpid > 0 && parts[2] != "" {
					exeByRPID[rpid] = parts[2]
				}
			}
		case strings.HasPrefix(ln, "AGE|"):
			parts := strings.SplitN(ln, "|", 3)
			if len(parts) == 3 {
				rpid, _ := strconv.Atoi(parts[1])
				age, _ := strconv.ParseInt(strings.TrimSpace(parts[2]), 10, 64)
				if rpid > 0 {
					ageByRPID[rpid] = age
				}
			}
		case strings.HasPrefix(ln, "ETMAC|"):
			parts := strings.SplitN(ln, "|", 3)
			if len(parts) == 3 {
				rpid, _ := strconv.Atoi(parts[1])
				if rpid > 0 {
					ageByRPID[rpid] = parsePSEtime(parts[2])
				}
			}
		case strings.HasPrefix(ln, "PROC|"):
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
		case strings.HasPrefix(ln, "PROCMAC|"):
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
		case strings.HasPrefix(ln, "PROF|"):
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
		case strings.HasPrefix(ln, "PROFR|"):
			parts := strings.SplitN(ln, "|", 3)
			if len(parts) == 3 {
				rpid, _ := strconv.Atoi(parts[1])
				prof := strings.TrimSpace(parts[2])
				if rpid > 0 && prof != "" {
					profByRPID[rpid] = prof
				}
			}
		case strings.HasPrefix(ln, "SESS|"):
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
		case strings.HasPrefix(ln, "SESSR|"):
			parts := strings.SplitN(ln, "|", 3)
			if len(parts) == 3 {
				rpid, _ := strconv.Atoi(parts[1])
				sess := strings.TrimSpace(parts[2])
				if rpid > 0 && sess != "" && sessByRPID[rpid] == "" {
					sessByRPID[rpid] = sess
				}
			}
		}
	}

	// Merge batched rpid-indexed attributes back onto original PIDs
	for rpid, origs := range origByRPID {
		for _, pid := range origs {
			pm := res.Procs[pid]
			if exe := exeByRPID[rpid]; exe != "" && pm.Exe == "" {
				pm.Exe = exe
			}
			if age, ok := ageByRPID[rpid]; ok && pm.Start == 0 {
				pm.AgeS = age
				pm.Start = nowEpoch - age
			}
			if prof := profByRPID[rpid]; prof != "" && pm.Profile == "" {
				pm.Profile = prof
			}
			if sess := sessByRPID[rpid]; sess != "" && pm.SessionID == "" {
				pm.SessionID = sess
			}
			res.Procs[pid] = pm
		}
	}
	return res
}
