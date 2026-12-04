package agent

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/bowd/livery/internal/identity"
	"github.com/bowd/livery/internal/launcher"
	"github.com/bowd/livery/internal/model"
	"github.com/bowd/livery/internal/secrets"
)

// Manager orchestrates persistent agent lifecycles (`agents/<name>.toml` + `agents/<name>.json`).
// Core operations (define/exec/status/resume/migrate/adopt-by-session-id) are 100% independent
// of Herdr; when Herdr is non-nil and available, background deploy/attach/in-place pause & adopt
// are automatically enabled.
type Manager struct {
	RepoRoot string
	Store    *identity.Store
	Secrets  *secrets.Store
	Direct   DirectRuntime
	Herdr    Runtime // optional background multiplexer runtime (nil or !Available() => direct-only)
	SelfBin  string  // path to `liv` executable for spawned `liv _agent exec` invocations
}

func NewManager(repoRoot string, store *identity.Store, sec *secrets.Store) *Manager {
	if store == nil {
		store = identity.NewStore("")
	}
	return &Manager{
		RepoRoot: repoRoot,
		Store:    store,
		Secrets:  sec,
		Herdr:    &HerdrRuntime{},
	}
}

func (m *Manager) selfBin() string {
	if strings.TrimSpace(m.SelfBin) != "" {
		return m.SelfBin
	}
	if exe, err := os.Executable(); err == nil && exe != "" {
		return exe
	}
	return "liv"
}

func (m *Manager) hasHerdr() bool {
	return m.Herdr != nil && m.Herdr.Available()
}

// AgentStatus combines declarative `agents/<name>.toml` with live runtime state (`agents/<name>.json`).
type AgentStatus struct {
	Name             string         `json:"name"`
	Description      string         `json:"description,omitempty"`
	Defined          bool           `json:"defined"`
	LiveState        string         `json:"live_state"` // "running" | "paused" | "stopped"
	Runtime          string         `json:"runtime,omitempty"`
	Handle           string         `json:"handle,omitempty"`
	PID              int            `json:"pid,omitempty"`
	Target           string         `json:"target,omitempty"`
	Harness          string         `json:"harness,omitempty"`
	Profile          string         `json:"profile,omitempty"`
	CWD              string         `json:"cwd,omitempty"`
	Roles            []string       `json:"roles,omitempty"`
	ActiveIdentityID string         `json:"active_identity_id,omitempty"`
	ActiveSessionID  string         `json:"active_session_id,omitempty"`
	Meta             map[string]any `json:"meta,omitempty"`
	PendingHandoff   string         `json:"pending_handoff,omitempty"`
	SessionCount     int            `json:"session_count"`
	UpdatedAt        string         `json:"updated_at,omitempty"`
	SpecPath         string         `json:"spec_path,omitempty"`
}

// BuildHarnessResumeArgs constructs the exact harness-native resume arguments for a session ID.
func BuildHarnessResumeArgs(harness, sessionID string) []string {
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return nil
	}
	switch launcher.NormalizeHarnessName(harness) {
	case "claude":
		return []string{"--resume", sid}
	case "codex":
		return []string{"resume", sid}
	case "agy":
		return []string{"--resume", sid}
	case "opencode":
		return []string{"--session", sid}
	default:
		return nil
	}
}

// ResolveSpec loads one persistent agent spec by name from the repo or synced local dir.
func (m *Manager) ResolveSpec(name string) (*model.AgentSpec, error) {
	spec, ok := model.FindAgentSpec(m.RepoRoot, name)
	if !ok || spec == nil {
		return nil, fmt.Errorf("unknown persistent agent %q (define one with `liv agent define %s --harness claude`)", name, name)
	}
	return spec, nil
}

// Status computes the live status of one persistent agent without requiring Herdr.
func (m *Manager) Status(ctx context.Context, name string) (*AgentStatus, error) {
	spec, hasSpec := model.FindAgentSpec(m.RepoRoot, name)
	ag, err := m.Store.GetAgentState(name)
	if err != nil {
		return nil, err
	}
	if !hasSpec && ag == nil {
		return nil, fmt.Errorf("unknown persistent agent %q", name)
	}

	st := &AgentStatus{
		Name:      name,
		Defined:   hasSpec,
		LiveState: "stopped",
		Meta:      map[string]any{},
	}
	if hasSpec {
		st.Description = spec.Description
		st.Target = spec.Target
		st.Harness = spec.Harness
		st.Profile = spec.Profile
		st.CWD = spec.CWD
		st.Roles = append([]string(nil), spec.Roles...)
		st.SpecPath = spec.Path
		for k, v := range spec.Meta {
			st.Meta[k] = v
		}
	}
	if ag != nil {
		if ag.Harness != "" && st.Harness == "" {
			st.Harness = ag.Harness
		}
		if ag.Profile != "" && st.Profile == "" {
			st.Profile = ag.Profile
		}
		if ag.CWD != "" && st.CWD == "" {
			st.CWD = ag.CWD
		}
		for k, v := range ag.Meta {
			st.Meta[k] = v
		}
		st.Runtime = ag.Runtime
		st.Handle = ag.HerdrTerminal
		st.PID = ag.RootPID
		st.ActiveIdentityID = ag.ActiveIdentityID
		st.ActiveSessionID = ag.ActiveSessionID
		st.PendingHandoff = ag.PendingHandoff
		st.SessionCount = len(ag.Sessions)
		st.UpdatedAt = ag.UpdatedAt

		// Live liveness check: Herdr runtime when handle was spawned in Herdr, else pure OS PID check.
		isRunning := false
		if ag.Runtime == "herdr" && ag.HerdrTerminal != "" && m.hasHerdr() {
			alive, _ := m.Herdr.IsAlive(ctx, ag.HerdrTerminal)
			isRunning = alive
		} else if ag.RootPID > 0 {
			isRunning = m.Direct.IsPIDAlive(ag.RootPID, ag.RootProcStart)
		}
		switch {
		case isRunning:
			st.LiveState = "running"
		case ag.ActiveSessionID != "":
			st.LiveState = "paused"
		default:
			st.LiveState = "stopped"
		}
	}
	return st, nil
}

// ListStatuses returns live statuses for all declared persistent agents and any local runtime states.
func (m *Manager) ListStatuses(ctx context.Context) ([]*AgentStatus, error) {
	specs := model.LoadAllAgents(m.RepoRoot)
	states, err := m.Store.ListAgentStates()
	if err != nil {
		return nil, err
	}
	namesMap := map[string]bool{}
	for name := range specs {
		namesMap[name] = true
	}
	for _, ag := range states {
		if ag != nil && ag.Name != "" {
			namesMap[ag.Name] = true
		}
	}
	names := make([]string, 0, len(namesMap))
	for n := range namesMap {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]*AgentStatus, 0, len(names))
	for _, n := range names {
		if st, err := m.Status(ctx, n); err == nil && st != nil {
			out = append(out, st)
		}
	}
	return out, nil
}

// ExecOptions controls in-process persistent agent execution (`liv _agent exec` or direct foreground).
type ExecOptions struct {
	ResumeSessionID string // explicit session ID to resume
	Fresh           bool   // start a brand-new session even if ActiveSessionID exists
	ExtraArgs       []string
	DryRun          bool
	HarnessOverride string
	ProfileOverride string
}

// PreparedExec holds the resolved command, environment, and minted identity before execve.
type PreparedExec struct {
	Spec            *model.AgentSpec
	Harness         string
	ProfileSpec     map[string]any
	ResolvedProfile string
	CWD             string
	ResumeSessionID string
	PassArgs        []string
	Record          *identity.Record
	RawToken        string
	EnvSet          map[string]string
}

// PrepareExec resolves profile, CWD, resume args, and mints a verified persistent identity
// in-process (when dryRun == false). Never places tokens on argv.
func (m *Manager) PrepareExec(name string, opts ExecOptions) (*PreparedExec, error) {
	spec, err := m.ResolveSpec(name)
	if err != nil {
		return nil, err
	}
	ag, err := m.Store.GetAgentState(name)
	if err != nil {
		return nil, err
	}

	harness := spec.Harness
	if strings.TrimSpace(opts.HarnessOverride) != "" {
		harness = launcher.NormalizeHarnessName(opts.HarnessOverride)
	}
	profileName := spec.Profile
	if strings.TrimSpace(opts.ProfileOverride) != "" {
		profileName = strings.TrimSpace(opts.ProfileOverride)
	}

	profiles := launcher.LoadAllProfiles(m.RepoRoot)
	var profSpec map[string]any
	resolvedProfile := ""
	if profileName != "" {
		profSpec, err = launcher.ResolveHarnessProfile(profiles, harness, profileName)
		if err != nil {
			return nil, err
		}
		resolvedProfile = fmt.Sprint(profSpec["profile"])
	} else if defSpec, ok := launcher.ResolveDefaultHarnessProfile(profiles, harness, m.RepoRoot); ok {
		profSpec = defSpec
		resolvedProfile = fmt.Sprint(profSpec["profile"])
	}

	cwd := model.ExpandHome(spec.CWD)
	if cwd == "" {
		cwd, _ = os.Getwd()
	}

	resumeSID := strings.TrimSpace(opts.ResumeSessionID)
	if resumeSID == "" && !opts.Fresh && ag != nil && strings.TrimSpace(ag.ActiveSessionID) != "" {
		// Only auto-resume if harness hasn't changed since the saved session
		if ag.Harness == "" || ag.Harness == harness {
			resumeSID = strings.TrimSpace(ag.ActiveSessionID)
		}
	}

	passArgs := append([]string(nil), spec.Args...)
	if resumeSID != "" {
		passArgs = append(passArgs, BuildHarnessResumeArgs(harness, resumeSID)...)
	}
	passArgs = append(passArgs, opts.ExtraArgs...)

	prep := &PreparedExec{
		Spec:            spec,
		Harness:         harness,
		ProfileSpec:     profSpec,
		ResolvedProfile: resolvedProfile,
		CWD:             cwd,
		ResumeSessionID: resumeSID,
		PassArgs:        passArgs,
	}
	if opts.DryRun {
		return prep, nil
	}

	rec, rawToken, err := m.Store.Mint(identity.MintOptions{
		Kind:     "persistent",
		Agent:    spec.Name,
		Roles:    spec.Roles,
		Harness:  harness,
		Profile:  resolvedProfile,
		CWD:      cwd,
		DocPaths: spec.DocPaths,
		Meta:     spec.Meta,
		RootPID:  os.Getpid(),
	})
	if err != nil {
		return nil, fmt.Errorf("identity mint: %w", err)
	}
	// If resuming a known session, pre-bind it immediately so status/pause stay accurate even before first hook turn.
	if resumeSID != "" {
		if bound, berr := m.Store.BindSession(rec.ID, rawToken, resumeSID, cwd, identity.VerifyOptions{SkipPIDCheck: true}); berr == nil && bound != nil {
			rec = bound
		}
	}
	identity.SyncHerdrLaunchLabels(rec)

	prep.Record = rec
	prep.RawToken = rawToken
	prep.EnvSet = map[string]string{
		identity.EnvIdentityID:    rec.ID,
		identity.EnvIdentityToken: rawToken,
	}
	return prep, nil
}

// Exec replaces the current process with the persistent agent's harness (`syscall.Exec`),
// working identically inside a plain terminal, tmux pane, SSH session, or Herdr tab.
func (m *Manager) Exec(name string, opts ExecOptions) error {
	prep, err := m.PrepareExec(name, opts)
	if err != nil {
		return err
	}
	if prep.CWD != "" {
		if st, serr := os.Stat(prep.CWD); serr == nil && st.IsDir() {
			_ = os.Chdir(prep.CWD)
		}
	}
	sec := m.Secrets
	if sec == nil {
		sec, err = secrets.NewStore()
		if err != nil {
			return err
		}
	}
	if prep.ProfileSpec != nil {
		return launcher.ExecProfileWithEnv(prep.ProfileSpec, prep.PassArgs, sec, prep.EnvSet)
	}
	return launcher.ExecDirectHarness(prep.Harness, prep.PassArgs, prep.EnvSet)
}

// LaunchOptions controls deploy / connect / resume / reload / migrate behavior.
type LaunchOptions struct {
	Background      bool // spawn detached in Herdr (`--bg`); false runs directly in foreground
	Attach          bool // attach after spawning in background
	Fresh           bool
	ResumeSessionID string
	ExtraArgs       []string
	WaitIdle        bool
	Force           bool
	PollInterval    time.Duration
	Timeout         time.Duration
	HandoffContent  string
	HarnessOverride string
	ProfileOverride string
	NoStart         bool // for `migrate --no-start`: archive + queue handoff without launching
}

func (m *Manager) buildExecArgv(name string, opts LaunchOptions) []string {
	argv := []string{m.selfBin(), "_agent", "exec", name}
	if opts.Fresh {
		argv = append(argv, "--fresh")
	} else if strings.TrimSpace(opts.ResumeSessionID) != "" {
		argv = append(argv, "--resume", strings.TrimSpace(opts.ResumeSessionID))
	}
	if strings.TrimSpace(opts.HarnessOverride) != "" {
		argv = append(argv, "--harness", strings.TrimSpace(opts.HarnessOverride))
	}
	if strings.TrimSpace(opts.ProfileOverride) != "" {
		argv = append(argv, "--profile", strings.TrimSpace(opts.ProfileOverride))
	}
	if len(opts.ExtraArgs) > 0 {
		argv = append(argv, "--")
		argv = append(argv, opts.ExtraArgs...)
	}
	return argv
}

func buildHerdrAgentLabels(spec *model.AgentSpec) map[string]string {
	labels := map[string]string{
		"livery.agent": spec.Name,
	}
	if len(spec.Roles) > 0 {
		labels["livery.roles"] = strings.Join(spec.Roles, ",")
	}
	if h, ok := spec.Meta["hyphae.handle"].(string); ok && strings.TrimSpace(h) != "" {
		labels["hyphae.handle"] = strings.TrimSpace(h)
	}
	return labels
}

// Deploy starts a persistent agent either directly in foreground (default without --bg)
// or in a kept background Herdr terminal (when opts.Background is true).
func (m *Manager) Deploy(ctx context.Context, name string, opts LaunchOptions) (string, error) {
	spec, err := m.ResolveSpec(name)
	if err != nil {
		return "", err
	}
	if !opts.Background {
		return "", m.Exec(name, ExecOptions{
			ResumeSessionID: opts.ResumeSessionID,
			Fresh:           opts.Fresh,
			ExtraArgs:       opts.ExtraArgs,
			HarnessOverride: opts.HarnessOverride,
			ProfileOverride: opts.ProfileOverride,
		})
	}
	if !m.hasHerdr() {
		return "", fmt.Errorf("background deploy requires Herdr (`hc` not found on PATH); omit `--bg` to run directly in this terminal")
	}

	cwd := model.ExpandHome(spec.CWD)
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	handle, err := m.Herdr.SpawnBackground(ctx, SpawnRequest{
		Name:     spec.Name,
		CWD:      cwd,
		ExecArgv: m.buildExecArgv(spec.Name, opts),
		Labels:   buildHerdrAgentLabels(spec),
	})
	if err != nil {
		return "", err
	}
	_, _ = m.Store.UpsertAgentState(spec.Name, func(ag *identity.AgentState) error {
		ag.State = "running"
		ag.Runtime = m.Herdr.Name()
		ag.HerdrTerminal = handle
		ag.Harness = spec.Harness
		ag.Profile = spec.Profile
		ag.CWD = cwd
		if opts.ResumeSessionID != "" {
			ag.ActiveSessionID = opts.ResumeSessionID
		}
		return nil
	})
	if opts.Attach {
		return handle, m.Herdr.Attach(ctx, handle)
	}
	return handle, nil
}

// SmartConnect implements bare `liv <name>`:
//   - running in Herdr -> attaches
//   - running directly in another terminal -> reports PID clearly (cannot steal raw TTY)
//   - paused -> resumes exact ActiveSessionID (foreground by default, or Herdr if --bg)
//   - stopped -> launches fresh (foreground by default, or Herdr if --bg)
func (m *Manager) SmartConnect(ctx context.Context, name string, opts LaunchOptions) error {
	st, err := m.Status(ctx, name)
	if err != nil {
		return err
	}
	switch st.LiveState {
	case "running":
		if st.Runtime == "herdr" && st.Handle != "" && m.hasHerdr() {
			return m.Herdr.Attach(ctx, st.Handle)
		}
		return fmt.Errorf("agent %q is already running directly (pid %d, cwd %s); exit it there or run `liv %s pause` first", name, st.PID, st.CWD, name)
	case "paused":
		opts.ResumeSessionID = st.ActiveSessionID
		_, err := m.Resume(ctx, name, opts)
		return err
	default:
		_, err := m.Deploy(ctx, name, opts)
		return err
	}
}

// Attach connects interactively to a running background agent terminal (requires Herdr).
func (m *Manager) Attach(ctx context.Context, name string) error {
	st, err := m.Status(ctx, name)
	if err != nil {
		return err
	}
	if st.Runtime != "herdr" || st.Handle == "" {
		return fmt.Errorf("agent %q has no background terminal to attach to (state=%s, runtime=%s); run `liv %s` directly or `liv %s deploy --bg` with Herdr", name, st.LiveState, st.Runtime, name, name)
	}
	if !m.hasHerdr() {
		return fmt.Errorf("hc binary not found on PATH; cannot attach to %s", st.Handle)
	}
	return m.Herdr.Attach(ctx, st.Handle)
}

// Pause gracefully stops a running persistent agent, preserving its verified `active_session_id`.
func (m *Manager) Pause(ctx context.Context, name string, opts LaunchOptions) (*AgentStatus, error) {
	st, err := m.Status(ctx, name)
	if err != nil {
		return nil, err
	}
	if st.LiveState != "running" {
		return st, nil
	}

	bannerSID := ""
	termClosed := false
	if st.Runtime == "herdr" && st.Handle != "" && m.hasHerdr() {
		res, err := m.Herdr.StopGraceful(ctx, st.Handle, st.Harness, opts.WaitIdle, opts.Force, opts.PollInterval, opts.Timeout)
		if err != nil {
			return nil, err
		}
		bannerSID = res.BannerSessionID
		termClosed = res.TerminalClosed
	} else if st.PID > 0 {
		ag, _ := m.Store.GetAgentState(name)
		startTok := ""
		if ag != nil {
			startTok = ag.RootProcStart
		}
		if err := m.Direct.StopPIDGraceful(ctx, st.PID, startTok, opts.Force); err != nil {
			return nil, err
		}
	}

	_, err = m.Store.UpsertAgentState(name, func(ag *identity.AgentState) error {
		if ag.ActiveSessionID == "" && bannerSID != "" {
			ag.ActiveSessionID = bannerSID
		}
		if ag.ActiveSessionID != "" {
			ag.State = "paused"
		} else {
			ag.State = "stopped"
		}
		ag.RootPID = 0
		ag.RootProcStart = ""
		if termClosed {
			ag.HerdrTerminal = ""
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return m.Status(ctx, name)
}

// Resume relaunches a paused persistent agent on its exact `active_session_id`.
func (m *Manager) Resume(ctx context.Context, name string, opts LaunchOptions) (string, error) {
	spec, err := m.ResolveSpec(name)
	if err != nil {
		return "", err
	}
	ag, err := m.Store.GetAgentState(name)
	if err != nil {
		return "", err
	}
	sid := strings.TrimSpace(opts.ResumeSessionID)
	if sid == "" && ag != nil {
		sid = strings.TrimSpace(ag.ActiveSessionID)
	}
	if sid == "" {
		return "", fmt.Errorf("agent %q has no saved session_id to resume (run `liv %s` to start a new session)", name, name)
	}
	opts.ResumeSessionID = sid
	opts.Fresh = false

	// If running in background mode and the agent's existing Herdr terminal is still open at a shell prompt, resume in-place!
	if opts.Background && m.hasHerdr() && ag != nil && ag.HerdrTerminal != "" {
		alive, hasTerm := m.Herdr.IsAlive(ctx, ag.HerdrTerminal)
		if alive {
			if opts.Attach {
				return ag.HerdrTerminal, m.Herdr.Attach(ctx, ag.HerdrTerminal)
			}
			return ag.HerdrTerminal, nil
		}
		if hasTerm {
			if err := m.Herdr.SendExec(ctx, ag.HerdrTerminal, m.buildExecArgv(spec.Name, opts)); err != nil {
				return "", err
			}
			_, _ = m.Store.UpsertAgentState(spec.Name, func(s *identity.AgentState) error {
				s.State = "running"
				s.Runtime = m.Herdr.Name()
				return nil
			})
			if opts.Attach {
				return ag.HerdrTerminal, m.Herdr.Attach(ctx, ag.HerdrTerminal)
			}
			return ag.HerdrTerminal, nil
		}
	}
	return m.Deploy(ctx, name, opts)
}

// Reload performs an atomic pause + resume to pick up updated binaries, roles, profile, or hooks.
func (m *Manager) Reload(ctx context.Context, name string, opts LaunchOptions) (string, error) {
	st, err := m.Status(ctx, name)
	if err != nil {
		return "", err
	}
	// Preserve Herdr background runtime when reloading a Herdr-hosted agent unless caller chose foreground.
	if st.Runtime == "herdr" && st.Handle != "" && m.hasHerdr() {
		opts.Background = true
	}
	if st.LiveState == "running" {
		if _, err := m.Pause(ctx, name, opts); err != nil {
			return "", err
		}
	}
	return m.Resume(ctx, name, opts)
}

// Migrate rolls a persistent agent over to a brand-new harness session under the SAME
// persistent identity & preserved `meta`, queuing any handoff doc for one-shot SessionStart
// injection. Works 100% independently of Herdr.
func (m *Manager) Migrate(ctx context.Context, name string, opts LaunchOptions) (string, error) {
	spec, err := m.ResolveSpec(name)
	if err != nil {
		return "", err
	}
	st, err := m.Status(ctx, name)
	if err != nil {
		return "", err
	}
	wasHerdr := st.Runtime == "herdr" && st.Handle != "" && m.hasHerdr()
	if st.LiveState == "running" {
		if _, err := m.Pause(ctx, name, opts); err != nil {
			return "", err
		}
	}
	if strings.TrimSpace(opts.HandoffContent) != "" {
		if _, err := m.Store.WriteAgentHandoff(name, opts.HandoffContent); err != nil {
			return "", err
		}
	}
	if _, err := m.Store.ArchiveAgentSession(name, "migrate"); err != nil {
		return "", err
	}
	// If caller switched harness/profile during migrate, persist updated spec cleanly when writable.
	if strings.TrimSpace(opts.HarnessOverride) != "" || strings.TrimSpace(opts.ProfileOverride) != "" {
		if strings.TrimSpace(opts.HarnessOverride) != "" {
			spec.Harness = launcher.NormalizeHarnessName(opts.HarnessOverride)
		}
		if strings.TrimSpace(opts.ProfileOverride) != "" {
			spec.Profile = strings.TrimSpace(opts.ProfileOverride)
		}
		_, _ = model.WriteAgentSpec(m.RepoRoot, spec)
	}
	if opts.NoStart {
		return "", nil
	}
	opts.Fresh = true
	opts.ResumeSessionID = ""
	if opts.Background || wasHerdr {
		if wasHerdr && m.hasHerdr() {
			ag, _ := m.Store.GetAgentState(name)
			if ag != nil && ag.HerdrTerminal != "" {
				if _, hasTerm := m.Herdr.IsAlive(ctx, ag.HerdrTerminal); hasTerm {
					if err := m.Herdr.SendExec(ctx, ag.HerdrTerminal, m.buildExecArgv(name, opts)); err != nil {
						return "", err
					}
					if opts.Attach {
						return ag.HerdrTerminal, m.Herdr.Attach(ctx, ag.HerdrTerminal)
					}
					return ag.HerdrTerminal, nil
				}
			}
		}
		opts.Background = true
		return m.Deploy(ctx, name, opts)
	}
	return m.Deploy(ctx, name, opts)
}
