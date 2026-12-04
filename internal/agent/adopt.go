package agent

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/bowd/livery/internal/identity"
	"github.com/bowd/livery/internal/launcher"
	"github.com/bowd/livery/internal/model"
)

// AdoptOptions configures adopting either:
//   - an existing session ID directly (`Harness` + `SessionID`, 100% `hc`-independent), OR
//   - a live Herdr terminal (`HerdrAddr`, in-place stop + re-exec with `liv _agent exec`).
type AdoptOptions struct {
	AsName      string
	Description string
	HerdrAddr   string // e.g. "t7" (optional; when empty, adopts SessionID directly without hc)
	Harness     string // required when HerdrAddr is empty
	SessionID   string // required when HerdrAddr is empty
	Profile     string
	CWD         string
	Roles       []string
	Args        []string
	DocPaths    []string
	Meta        map[string]any
	WaitIdle    bool
	Force       bool
	ResumeNow   bool // immediately exec/resume in foreground (direct mode) or attach (Herdr mode)
	Poll        time.Duration
	Timeout     time.Duration
}

// AdoptResult summarizes an adoption operation.
type AdoptResult struct {
	Name      string `json:"name"`
	Mode      string `json:"mode"` // "direct-session" | "herdr-in-place"
	Harness   string `json:"harness"`
	Profile   string `json:"profile,omitempty"`
	CWD       string `json:"cwd,omitempty"`
	SessionID string `json:"session_id"`
	Handle    string `json:"handle,omitempty"`
	SpecPath  string `json:"spec_path"`
}

// Adopt binds an existing harness session into a declared persistent Livery agent (`agents/<name>.toml`
// + `agents/<name>.json`). Works without Herdr when given `--harness <h> <session-id>`, and supports
// lossless in-place adoption when given a live Herdr terminal address.
func (m *Manager) Adopt(ctx context.Context, opts AdoptOptions) (*AdoptResult, error) {
	name := strings.TrimSpace(opts.AsName)
	if err := model.ValidateAgentName(name); err != nil {
		return nil, err
	}

	// Path A: Direct `hc`-independent adoption by explicit harness + session ID
	if strings.TrimSpace(opts.HerdrAddr) == "" {
		harness := launcher.NormalizeHarnessName(opts.Harness)
		if harness == "" {
			return nil, fmt.Errorf("--harness is required when adopting a session ID directly (claude|codex|agy|opencode)")
		}
		sid := strings.TrimSpace(opts.SessionID)
		if sid == "" {
			return nil, fmt.Errorf("session ID is required")
		}
		cwd := strings.TrimSpace(opts.CWD)
		if cwd == "" {
			cwd, _ = os.Getwd()
		}
		spec, err := m.ensureAdoptedSpec(name, harness, opts.Profile, cwd, opts)
		if err != nil {
			return nil, err
		}
		_, err = m.Store.UpsertAgentState(name, func(ag *identity.AgentState) error {
			ag.State = "paused"
			ag.Runtime = "direct"
			ag.ActiveSessionID = sid
			ag.Harness = spec.Harness
			ag.Profile = spec.Profile
			ag.CWD = model.ExpandHome(spec.CWD)
			for k, v := range spec.Meta {
				if _, exists := ag.Meta[k]; !exists {
					ag.Meta[k] = v
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		res := &AdoptResult{
			Name:      name,
			Mode:      "direct-session",
			Harness:   spec.Harness,
			Profile:   spec.Profile,
			CWD:       spec.CWD,
			SessionID: sid,
			SpecPath:  spec.Path,
		}
		if opts.ResumeNow {
			if err := m.Exec(name, ExecOptions{ResumeSessionID: sid}); err != nil {
				return res, err
			}
		}
		return res, nil
	}

	// Path B: In-place Herdr terminal adoption (same OS user, zero file copy)
	if !m.hasHerdr() {
		return nil, fmt.Errorf("adopting a Herdr terminal (%s) requires `hc` on PATH; to adopt without Herdr pass `--harness <h> <session-id>`", opts.HerdrAddr)
	}
	snap, err := m.Herdr.InspectTerminal(ctx, opts.HerdrAddr)
	if err != nil {
		return nil, err
	}
	if snap.Machine != "" {
		return nil, fmt.Errorf("remote Herdr terminal %q is on machine %q; run `liv agent adopt` on that host (cross-host dispatch is Phase 3)", snap.Address, snap.Machine)
	}

	stopRes, err := m.Herdr.StopGraceful(ctx, snap.Address, snap.Harness, opts.WaitIdle, opts.Force, opts.Poll, opts.Timeout)
	if err != nil {
		return nil, err
	}
	sid := strings.TrimSpace(opts.SessionID)
	if sid == "" {
		sid = strings.TrimSpace(stopRes.BannerSessionID)
	}
	if sid == "" {
		sid = strings.TrimSpace(snap.SessionID)
	}
	if sid == "" {
		return nil, fmt.Errorf("could not determine exact session ID for %s after exit; pass --session <id> explicitly", snap.Address)
	}

	profile := strings.TrimSpace(opts.Profile)
	if profile == "" {
		profile = snap.Profile
	}
	cwd := strings.TrimSpace(opts.CWD)
	if cwd == "" {
		cwd = snap.CWD
	}
	spec, err := m.ensureAdoptedSpec(name, snap.Harness, profile, cwd, opts)
	if err != nil {
		return nil, err
	}

	handle := snap.Address
	if stopRes.TerminalClosed {
		// Direct PID-1 terminal closed on exit -> spawn a kept wrapped terminal so future pause/reload work in-place
		handle, err = m.Herdr.SpawnBackground(ctx, SpawnRequest{
			Name:     spec.Name,
			CWD:      model.ExpandHome(spec.CWD),
			ExecArgv: m.buildExecArgv(spec.Name, LaunchOptions{ResumeSessionID: sid}),
			Labels:   buildHerdrAgentLabels(spec),
		})
		if err != nil {
			return nil, err
		}
	} else {
		_ = m.Herdr.SetLabels(ctx, handle, buildHerdrAgentLabels(spec))
		if err := m.Herdr.SendExec(ctx, handle, m.buildExecArgv(spec.Name, LaunchOptions{ResumeSessionID: sid})); err != nil {
			return nil, err
		}
	}

	_, err = m.Store.UpsertAgentState(name, func(ag *identity.AgentState) error {
		ag.State = "running"
		ag.Runtime = m.Herdr.Name()
		ag.HerdrTerminal = handle
		ag.ActiveSessionID = sid
		ag.Harness = spec.Harness
		ag.Profile = spec.Profile
		ag.CWD = model.ExpandHome(spec.CWD)
		for k, v := range spec.Meta {
			if _, exists := ag.Meta[k]; !exists {
				ag.Meta[k] = v
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	res := &AdoptResult{
		Name:      name,
		Mode:      "herdr-in-place",
		Harness:   spec.Harness,
		Profile:   spec.Profile,
		CWD:       spec.CWD,
		SessionID: sid,
		Handle:    handle,
		SpecPath:  spec.Path,
	}
	if opts.ResumeNow {
		if err := m.Herdr.Attach(ctx, handle); err != nil {
			return res, err
		}
	}
	return res, nil
}

func (m *Manager) ensureAdoptedSpec(name, harness, profile, cwd string, opts AdoptOptions) (*model.AgentSpec, error) {
	existing, ok := model.FindAgentSpec(m.RepoRoot, name)
	if ok && existing != nil {
		// Merge any explicitly supplied flags onto existing spec
		changed := false
		if opts.Description != "" && existing.Description != opts.Description {
			existing.Description = opts.Description
			changed = true
		}
		if len(opts.Roles) > 0 {
			existing.Roles = opts.Roles
			changed = true
		}
		if len(opts.Args) > 0 {
			existing.Args = opts.Args
			changed = true
		}
		if len(opts.DocPaths) > 0 {
			existing.DocPaths = opts.DocPaths
			changed = true
		}
		if len(opts.Meta) > 0 {
			if existing.Meta == nil {
				existing.Meta = map[string]any{}
			}
			for k, v := range opts.Meta {
				existing.Meta[k] = v
			}
			changed = true
		}
		if changed {
			if _, err := model.WriteAgentSpec(m.RepoRoot, existing); err != nil {
				return nil, err
			}
		}
		return existing, nil
	}

	spec := &model.AgentSpec{
		Name:        name,
		Description: opts.Description,
		Harness:     harness,
		Profile:     profile,
		CWD:         cwd,
		Roles:       opts.Roles,
		Args:        opts.Args,
		DocPaths:    opts.DocPaths,
		Meta:        opts.Meta,
	}
	if _, err := model.WriteAgentSpec(m.RepoRoot, spec); err != nil {
		return nil, err
	}
	return spec, nil
}
