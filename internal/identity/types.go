package identity

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/bowd/livery/internal/model"
)

const (
	EnvIdentityID    = "LIVERY_IDENTITY_ID"
	EnvIdentityToken = "LIVERY_IDENTITY_TOKEN"
	EnvStateDir      = "LIVERY_STATE_DIR"

	ExitUnverified = 3

	SchemaVersion     = 1
	MaxMetaValueBytes = 4096
	MaxMetaTotalBytes = 32768
	MaxDocBytes       = 256 * 1024
	MaxHookStdinBytes = 1024 * 1024
)

var (
	validIDRe      = regexp.MustCompile(`^(liv|eph)_[0-9A-HJKMNP-TV-Z]{26}$`)
	validMetaKeyRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)
	validRoleRe    = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._/-]{0,63}$`)

	reservedMetaKeys = map[string]bool{
		"id":         true,
		"kind":       true,
		"name":       true,
		"agent":      true,
		"roles":      true,
		"role":       true,
		"target":     true,
		"harness":    true,
		"profile":    true,
		"cwd":        true,
		"os_user":    true,
		"uid":        true,
		"session_id": true,
		"doc_paths":  true,
	}
)

// Record is a per-invocation verifiable identity stored at <stateDir>/identities/<id>.json (0600).
// Raw tokens are NEVER written to disk; only TokenSHA256 is stored.
type Record struct {
	SchemaVersion  int            `json:"schema_version"`
	ID             string         `json:"id"`
	Kind           string         `json:"kind"` // "persistent" | "ephemeral"
	Agent          string         `json:"agent,omitempty"`
	OSUser         string         `json:"os_user,omitempty"`
	UID            int            `json:"uid"`
	Roles          []string       `json:"roles"`
	Harness        string         `json:"harness"`
	Profile        string         `json:"profile,omitempty"`
	CWD            string         `json:"cwd,omitempty"`
	DocPaths       []string       `json:"doc_paths,omitempty"`
	TokenSHA256    string         `json:"token_sha256"`
	RootPID        int            `json:"root_pid"`
	RootProcStart  string         `json:"root_proc_start,omitempty"`
	HerdrTerminal  string         `json:"herdr_terminal,omitempty"`
	SessionID      string         `json:"session_id,omitempty"`
	SessionBoundAt string         `json:"session_bound_at,omitempty"`
	LastInjectSHA  string         `json:"last_inject_sha,omitempty"`
	LastInjectAt   string         `json:"last_inject_at,omitempty"`
	Meta           map[string]any `json:"meta"`
	PendingHandoff string         `json:"pending_handoff,omitempty"`
	State          string         `json:"state"` // "active" | "closed"
	CreatedAt      string         `json:"created_at"`
	UpdatedAt      string         `json:"updated_at"`
}

// SessionArchive records a completed harness session for a persistent agent.
type SessionArchive struct {
	IdentityID  string `json:"identity_id"`
	SessionID   string `json:"session_id"`
	Harness     string `json:"harness"`
	CWD         string `json:"cwd,omitempty"`
	StartedAt   string `json:"started_at"`
	EndedAt     string `json:"ended_at"`
	Reason      string `json:"reason,omitempty"`
	HandoffPath string `json:"handoff_path,omitempty"`
}

// AgentState tracks long-running persistent agent state across pause/resume/reload/migrate
// at <stateDir>/agents/<name>.json (0600).
type AgentState struct {
	SchemaVersion    int              `json:"schema_version"`
	Name             string           `json:"name"`
	State            string           `json:"state"` // "running" | "paused" | "stopped"
	ActiveIdentityID string           `json:"active_identity_id,omitempty"`
	ActiveSessionID  string           `json:"active_session_id,omitempty"`
	Runtime          string           `json:"runtime,omitempty"` // "direct" | "herdr"
	RootPID          int              `json:"root_pid,omitempty"`
	RootProcStart    string           `json:"root_proc_start,omitempty"`
	HerdrTerminal    string           `json:"herdr_terminal,omitempty"`
	HerdrMachine     string           `json:"herdr_machine,omitempty"`
	Harness          string           `json:"harness,omitempty"`
	Profile          string           `json:"profile,omitempty"`
	CWD              string           `json:"cwd,omitempty"`
	Meta             map[string]any   `json:"meta"`
	PendingHandoff   string           `json:"pending_handoff,omitempty"`
	Sessions         []SessionArchive `json:"sessions,omitempty"`
	UpdatedAt        string           `json:"updated_at"`
}

// DocRef describes a markdown document resolved dynamically for an identity.
type DocRef struct {
	Path       string `json:"path"`
	Layer      string `json:"layer"` // repo-role | repo-agent | explicit | livery-fallback | handoff
	RoleOrName string `json:"role_or_name,omitempty"`
	Bytes      int    `json:"bytes"`
	SHA256     string `json:"sha256"`
	Content    string `json:"-"`
}

// MintOptions configures a newly minted invocation identity.
type MintOptions struct {
	Kind          string // "ephemeral" (default) | "persistent"
	Agent         string
	Roles         []string
	Harness       string
	Profile       string
	CWD           string
	DocPaths      []string
	Meta          map[string]any
	RootPID       int
	HerdrTerminal string
	Now           func() time.Time
}

// VerifyOptions controls identity verification behavior (mainly for deterministic testing).
type VerifyOptions struct {
	CallerPID     int
	SkipPIDCheck  bool
	HerdrTerminal string
	SkipHerdrSync bool
	Now           func() time.Time
}

// Client defines the verification & mutation contract shared across Tier 1/2 (local state)
// and future Tier 3 (`livd` Unix socket) backends without changing CLI or hook callers.
type Client interface {
	Verify(id, token string, opts VerifyOptions) (*Record, error)
	MetaSet(id, token, key string, val any, opts VerifyOptions) (*Record, error)
	MetaUnset(id, token, key string, opts VerifyOptions) (*Record, error)
	BindSession(id, token, sessionID, cwd string, opts VerifyOptions) (*Record, error)
	UpdateInjectSHA(id, token, sha string, clearHandoff bool, opts VerifyOptions) error
	WriteHandoff(id, token, content string, opts VerifyOptions) (string, error)
	ReadHandoff(id, token string, last bool, opts VerifyOptions) (path string, content string, err error)
	ClearHandoff(id, token string, opts VerifyOptions) error
}

// DefaultStateDir resolves the runtime state directory ($LIVERY_STATE_DIR > $XDG_STATE_HOME/livery > ~/.local/state/livery).
func DefaultStateDir() string {
	if v := strings.TrimSpace(os.Getenv(EnvStateDir)); v != "" {
		return model.ExpandHome(v)
	}
	if xdg := strings.TrimSpace(os.Getenv("XDG_STATE_HOME")); xdg != "" {
		return filepath.Join(model.ExpandHome(xdg), "livery")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "state", "livery")
}

// ValidateID checks that an identity ID is strictly well-formed (defeats path traversal).
func ValidateID(id string) error {
	if !validIDRe.MatchString(id) {
		return fmt.Errorf("invalid identity id %q", id)
	}
	return nil
}

// ValidateRole checks a role name is safe for path construction (no "..", no leading "/").
func ValidateRole(role string) error {
	role = strings.TrimSpace(role)
	if role == "" || !validRoleRe.MatchString(role) || strings.Contains(role, "..") || strings.HasPrefix(role, "/") {
		return fmt.Errorf("invalid role name %q", role)
	}
	return nil
}

// ValidateMetaKey ensures agent-controlled metadata keys follow policy and cannot overwrite operator fields.
func ValidateMetaKey(key string) error {
	if !validMetaKeyRe.MatchString(key) {
		return fmt.Errorf("invalid metadata key %q (must match ^[a-z0-9][a-z0-9._-]{0,63}$)", key)
	}
	if reservedMetaKeys[key] {
		return fmt.Errorf("metadata key %q is operator-controlled and read-only to agents", key)
	}
	return nil
}

// ValidateMetaValue rejects secret literals and oversized values.
func ValidateMetaValue(key string, val any) error {
	if err := checkNoSecretInValue(key, val); err != nil {
		return err
	}
	b, err := json.Marshal(val)
	if err != nil {
		return fmt.Errorf("metadata value for %q is not JSON-serializable: %w", key, err)
	}
	if len(b) > MaxMetaValueBytes {
		return fmt.Errorf("metadata value for %q exceeds %d bytes", key, MaxMetaValueBytes)
	}
	return nil
}

func ValidateMetaMapSize(meta map[string]any) error {
	b, err := json.Marshal(meta)
	if err != nil {
		return err
	}
	if len(b) > MaxMetaTotalBytes {
		return fmt.Errorf("total metadata exceeds %d bytes", MaxMetaTotalBytes)
	}
	return nil
}

func checkNoSecretInValue(path string, v any) error {
	switch x := v.(type) {
	case string:
		if model.LooksLikeSecretValue(x) {
			return fmt.Errorf("refusing to store secret-like literal in metadata %q", path)
		}
	case []any:
		for i, el := range x {
			if err := checkNoSecretInValue(fmt.Sprintf("%s[%d]", path, i), el); err != nil {
				return err
			}
		}
	case []string:
		for i, el := range x {
			if model.LooksLikeSecretValue(el) {
				return fmt.Errorf("refusing to store secret-like literal in metadata %q[%d]", path, i)
			}
		}
	case map[string]any:
		for k, el := range x {
			if err := checkNoSecretInValue(path+"."+k, el); err != nil {
				return err
			}
		}
	}
	return nil
}

// HasInjectableContext reports whether an identity has any roles, agent name, explicit docs,
// agent metadata, or a pending handoff worth injecting via hooks.
// Plain ephemeral launches with zero roles/meta/docs/handoff still verify and bind session_id
// without adding prompt noise.
func (r *Record) HasInjectableContext() bool {
	if r == nil {
		return false
	}
	if r.Kind == "persistent" || strings.TrimSpace(r.Agent) != "" {
		return true
	}
	if len(r.Roles) > 0 || len(r.DocPaths) > 0 || len(r.Meta) > 0 || strings.TrimSpace(r.PendingHandoff) != "" {
		return true
	}
	return false
}
