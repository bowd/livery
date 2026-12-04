package identity

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"
)

type procInfo struct {
	ppid  int
	start string
}

// ProcessStartID returns a stable start-time token for pid to defeat PID reuse across verification.
func ProcessStartID(pid int) string {
	if pid <= 0 {
		return ""
	}
	if info, ok := readProcInfo(pid); ok {
		return info.start
	}
	return ""
}

// IsProcessAlive returns true when pid currently exists and (when expectedStart is non-empty)
// still matches its recorded process start-time token, preventing PID-reuse false positives.
func IsProcessAlive(pid int, expectedStart string) bool {
	if pid <= 0 {
		return false
	}
	info, ok := readProcInfo(pid)
	if !ok {
		return false
	}
	if expectedStart != "" && info.start != "" && info.start != expectedStart {
		return false
	}
	return true
}

// IsAncestorPID verifies that rootPID is either callerPID itself or an ancestor of callerPID,
// and (when expectedStart is non-empty) that rootPID's process start token still matches.
func IsAncestorPID(callerPID, rootPID int, expectedStart string) bool {
	if callerPID <= 0 || rootPID <= 0 {
		return false
	}
	visited := map[int]bool{}
	cur := callerPID
	for depth := 0; depth < 64 && cur > 0; depth++ {
		if visited[cur] {
			return false
		}
		visited[cur] = true
		info, ok := readProcInfo(cur)
		if !ok {
			return false
		}
		if cur == rootPID {
			if expectedStart != "" && info.start != "" && info.start != expectedStart {
				return false
			}
			return true
		}
		if info.ppid <= 0 || info.ppid == cur {
			return false
		}
		cur = info.ppid
	}
	return false
}

func readProcInfo(pid int) (procInfo, bool) {
	if runtime.GOOS == "linux" {
		if info, ok := readLinuxProcStat(pid); ok {
			return info, true
		}
	}
	return readPSProcInfo(pid)
}

// readLinuxProcStat parses /proc/<pid>/stat with zero subprocess forks.
// Format: `<pid> (<comm>) <state> <ppid> ... <starttime (field 22)> ...`
func readLinuxProcStat(pid int) (procInfo, bool) {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return procInfo{}, false
	}
	s := string(raw)
	closeIdx := strings.LastIndex(s, ") ")
	if closeIdx == -1 {
		return procInfo{}, false
	}
	fields := strings.Fields(s[closeIdx+2:])
	// After ") ", field[0]=state (field 3), field[1]=ppid (field 4), ..., field[19]=starttime (field 22).
	if len(fields) < 20 {
		return procInfo{}, false
	}
	ppid, err := strconv.Atoi(fields[1])
	if err != nil {
		return procInfo{}, false
	}
	return procInfo{ppid: ppid, start: fields[19]}, true
}

func readPSProcInfo(pid int) (procInfo, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "ps", "-o", "ppid=,lstart=", "-p", strconv.Itoa(pid))
	cmd.Env = append(os.Environ(), "LC_ALL=C", "LANG=C")
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return procInfo{}, false
	}
	line := strings.TrimSpace(stdout.String())
	if line == "" {
		return procInfo{}, false
	}
	parts := strings.Fields(line)
	if len(parts) < 2 {
		return procInfo{}, false
	}
	ppid, err := strconv.Atoi(parts[0])
	if err != nil {
		return procInfo{}, false
	}
	start := strings.Join(parts[1:], " ")
	return procInfo{ppid: ppid, start: start}, true
}
