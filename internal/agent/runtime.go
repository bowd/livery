package agent

import (
	"context"
	"fmt"
	"syscall"
	"time"

	"github.com/bowd/livery/internal/identity"
)

// SpawnRequest describes a background terminal spawn for a persistent agent.
type SpawnRequest struct {
	Name     string
	CWD      string
	ExecArgv []string // e.g. ["liv", "_agent", "exec", "tally", "--resume", "<sid>"]
	Labels   map[string]string
}

// StopResult captures the outcome of gracefully stopping a running agent process.
type StopResult struct {
	Exited          bool
	TerminalClosed  bool
	BannerSessionID string
}

// TerminalSnapshot summarizes a running terminal inspected for `liv agent adopt <addr>`.
type TerminalSnapshot struct {
	Address    string
	Machine    string
	Harness    string
	Profile    string
	CWD        string
	State      string
	PID        int
	Argv       []string
	TermArgv   []string
	SessionID  string
	Where      string
	DirectPID1 bool
}

// Runtime abstracts optional background terminal multiplexers (Herdr today; tmux or others later)
// away from the `hc`-independent persistent agent lifecycle core.
type Runtime interface {
	Name() string
	Available() bool
	SpawnBackground(ctx context.Context, req SpawnRequest) (handle string, err error)
	SendExec(ctx context.Context, handle string, execArgv []string) error
	Attach(ctx context.Context, handle string) error
	IsAlive(ctx context.Context, handle string) (alive bool, hasTerminal bool)
	SetLabels(ctx context.Context, handle string, labels map[string]string) error
	StopGraceful(ctx context.Context, handle, harness string, waitIdle, force bool, poll, timeout time.Duration) (StopResult, error)
	InspectTerminal(ctx context.Context, addr string) (*TerminalSnapshot, error)
}

// DirectRuntime is the zero-dependency local OS runtime (`direct`).
// Foreground launches run via `syscall.Exec` directly in the caller's terminal;
// liveness and pause operate directly on OS PIDs with no multiplexer required.
type DirectRuntime struct{}

func (DirectRuntime) Name() string    { return "direct" }
func (DirectRuntime) Available() bool { return true }

// IsPIDAlive checks whether a local direct-mode process is still running (defeating PID reuse).
func (DirectRuntime) IsPIDAlive(pid int, startToken string) bool {
	return identity.IsProcessAlive(pid, startToken)
}

// StopPIDGraceful sends SIGINT then SIGTERM to a local direct-mode harness PID and waits up to 8s.
func (DirectRuntime) StopPIDGraceful(ctx context.Context, pid int, startToken string, force bool) error {
	if pid <= 0 || !identity.IsProcessAlive(pid, startToken) {
		return nil
	}
	sig := syscall.SIGINT
	if force {
		sig = syscall.SIGTERM
	}
	if err := syscall.Kill(pid, sig); err != nil && err != syscall.ESRCH {
		return fmt.Errorf("signal pid %d: %w", pid, err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if !identity.IsProcessAlive(pid, startToken) {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
	// Escalate to SIGTERM if still alive after SIGINT
	if !force {
		_ = syscall.Kill(pid, syscall.SIGTERM)
		deadline = time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			if !identity.IsProcessAlive(pid, startToken) {
				return nil
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(200 * time.Millisecond):
			}
		}
	}
	if identity.IsProcessAlive(pid, startToken) {
		return fmt.Errorf("process %d did not exit cleanly", pid)
	}
	return nil
}
