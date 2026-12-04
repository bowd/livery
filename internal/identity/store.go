package identity

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

const crockfordAlphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// Store manages local 0600 identity & persistent agent state files with flock concurrency safety.
type Store struct {
	StateDir string
}

func NewStore(stateDir string) *Store {
	if strings.TrimSpace(stateDir) == "" {
		stateDir = DefaultStateDir()
	}
	return &Store{StateDir: stateDir}
}

func (s *Store) identitiesDir() string { return filepath.Join(s.StateDir, "identities") }
func (s *Store) agentsDir() string     { return filepath.Join(s.StateDir, "agents") }
func (s *Store) handoffsDir() string   { return filepath.Join(s.StateDir, "handoffs") }
func (s *Store) lockPath() string      { return filepath.Join(s.StateDir, ".identity.lock") }

func (s *Store) identityPath(id string) string {
	return filepath.Join(s.identitiesDir(), id+".json")
}

func (s *Store) agentStatePath(name string) string {
	return filepath.Join(s.agentsDir(), name+".json")
}

func (s *Store) ensureDirs() error {
	for _, d := range []string{s.StateDir, s.identitiesDir(), s.agentsDir(), s.handoffsDir()} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
		_ = os.Chmod(d, 0o700)
	}
	return nil
}

func (s *Store) withLock(fn func() error) error {
	if err := s.ensureDirs(); err != nil {
		return err
	}
	lf, err := os.OpenFile(s.lockPath(), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lf.Close()
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer func() { _ = syscall.Flock(int(lf.Fd()), syscall.LOCK_UN) }()
	return fn()
}

func atomicWriteFile0600(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		cleanup()
		return err
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return err
	}
	return os.Rename(tmpName, path)
}

func writeJSON0600(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	return atomicWriteFile0600(path, b)
}

func readRecordFile(path string) (*Record, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var rec Record
	if err := json.Unmarshal(b, &rec); err != nil {
		return nil, fmt.Errorf("corrupt identity state: %w", err)
	}
	if rec.Meta == nil {
		rec.Meta = map[string]any{}
	}
	if rec.Roles == nil {
		rec.Roles = []string{}
	}
	return &rec, nil
}

func readAgentStateFile(path string) (*AgentState, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var st AgentState
	if err := json.Unmarshal(b, &st); err != nil {
		return nil, fmt.Errorf("corrupt agent state: %w", err)
	}
	if st.Meta == nil {
		st.Meta = map[string]any{}
	}
	return &st, nil
}

func newULID(now time.Time) (string, error) {
	var raw [16]byte
	ms := uint64(now.UnixMilli())
	raw[0] = byte(ms >> 40)
	raw[1] = byte(ms >> 32)
	raw[2] = byte(ms >> 24)
	raw[3] = byte(ms >> 16)
	raw[4] = byte(ms >> 8)
	raw[5] = byte(ms)
	if _, err := rand.Read(raw[6:]); err != nil {
		return "", err
	}
	var out [26]byte
	// Timestamp (48 bits -> 10 base32 chars)
	out[0] = crockfordAlphabet[(raw[0]&224)>>5]
	out[1] = crockfordAlphabet[raw[0]&31]
	out[2] = crockfordAlphabet[(raw[1]&248)>>3]
	out[3] = crockfordAlphabet[((raw[1]&7)<<2)|((raw[2]&192)>>6)]
	out[4] = crockfordAlphabet[(raw[2]&62)>>1]
	out[5] = crockfordAlphabet[((raw[2]&1)<<4)|((raw[3]&240)>>4)]
	out[6] = crockfordAlphabet[((raw[3]&15)<<1)|((raw[4]&128)>>7)]
	out[7] = crockfordAlphabet[(raw[4]&124)>>2]
	out[8] = crockfordAlphabet[((raw[4]&3)<<3)|((raw[5]&224)>>5)]
	out[9] = crockfordAlphabet[raw[5]&31]
	// Randomness (80 bits -> 16 base32 chars)
	out[10] = crockfordAlphabet[(raw[6]&248)>>3]
	out[11] = crockfordAlphabet[((raw[6]&7)<<2)|((raw[7]&192)>>6)]
	out[12] = crockfordAlphabet[(raw[7]&62)>>1]
	out[13] = crockfordAlphabet[((raw[7]&1)<<4)|((raw[8]&240)>>4)]
	out[14] = crockfordAlphabet[((raw[8]&15)<<1)|((raw[9]&128)>>7)]
	out[15] = crockfordAlphabet[(raw[9]&124)>>2]
	out[16] = crockfordAlphabet[((raw[9]&3)<<3)|((raw[10]&224)>>5)]
	out[17] = crockfordAlphabet[raw[10]&31]
	out[18] = crockfordAlphabet[(raw[11]&248)>>3]
	out[19] = crockfordAlphabet[((raw[11]&7)<<2)|((raw[12]&192)>>6)]
	out[20] = crockfordAlphabet[(raw[12]&62)>>1]
	out[21] = crockfordAlphabet[((raw[12]&1)<<4)|((raw[13]&240)>>4)]
	out[22] = crockfordAlphabet[((raw[13]&15)<<1)|((raw[14]&128)>>7)]
	out[23] = crockfordAlphabet[(raw[14]&124)>>2]
	out[24] = crockfordAlphabet[((raw[14]&3)<<3)|((raw[15]&224)>>5)]
	out[25] = crockfordAlphabet[raw[15]&31]
	return string(out[:]), nil
}

func newSecretToken() (string, string, error) {
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", "", err
	}
	raw := hex.EncodeToString(buf[:])
	return raw, sha256Hex(raw), nil
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func dedupStrings(in []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(in))
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

// Mint creates a new verifiable invocation identity, writes identities/<id>.json (0600),
// and returns the record plus the raw in-memory secret token (never persisted to disk).
func (s *Store) Mint(opts MintOptions) (*Record, string, error) {
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	now := nowFn().UTC()
	nowStr := now.Format(time.RFC3339)

	kind := strings.TrimSpace(opts.Kind)
	if kind == "" {
		if strings.TrimSpace(opts.Agent) != "" {
			kind = "persistent"
		} else {
			kind = "ephemeral"
		}
	}
	if kind != "persistent" && kind != "ephemeral" {
		return nil, "", fmt.Errorf("invalid identity kind %q", kind)
	}
	prefix := "eph_"
	if kind == "persistent" {
		prefix = "liv_"
	}

	roles := dedupStrings(opts.Roles)
	for _, r := range roles {
		if err := ValidateRole(r); err != nil {
			return nil, "", err
		}
	}

	meta := map[string]any{}
	for k, v := range opts.Meta {
		if err := ValidateMetaKey(k); err != nil {
			return nil, "", err
		}
		if err := ValidateMetaValue(k, v); err != nil {
			return nil, "", err
		}
		meta[k] = v
	}
	if err := ValidateMetaMapSize(meta); err != nil {
		return nil, "", err
	}

	ulid, err := newULID(now)
	if err != nil {
		return nil, "", err
	}
	rawToken, tokenHash, err := newSecretToken()
	if err != nil {
		return nil, "", err
	}

	pid := opts.RootPID
	if pid <= 0 {
		pid = os.Getpid()
	}
	procStart := ProcessStartID(pid)

	cwd := strings.TrimSpace(opts.CWD)
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	herdrTerm := strings.TrimSpace(opts.HerdrTerminal)
	if herdrTerm == "" {
		herdrTerm = strings.TrimSpace(os.Getenv("HC_TERMINAL_ID"))
	}

	osUser := ""
	if u, err := user.Current(); err == nil && u != nil {
		osUser = u.Username
	}
	uid := os.Getuid()

	rec := &Record{
		SchemaVersion: SchemaVersion,
		ID:            prefix + ulid,
		Kind:          kind,
		Agent:         strings.TrimSpace(opts.Agent),
		OSUser:        osUser,
		UID:           uid,
		Roles:         roles,
		Harness:       strings.TrimSpace(opts.Harness),
		Profile:       strings.TrimSpace(opts.Profile),
		CWD:           cwd,
		DocPaths:      dedupStrings(opts.DocPaths),
		TokenSHA256:   tokenHash,
		RootPID:       pid,
		RootProcStart: procStart,
		HerdrTerminal: herdrTerm,
		Meta:          meta,
		State:         "active",
		CreatedAt:     nowStr,
		UpdatedAt:     nowStr,
	}

	err = s.withLock(func() error {
		// For persistent agents, merge existing agent-mutable meta (existing agent state takes precedence
		// over TOML defaults, while newly added defaults are seeded).
		if rec.Kind == "persistent" && rec.Agent != "" {
			ap := s.agentStatePath(rec.Agent)
			ag, aerr := readAgentStateFile(ap)
			if aerr != nil && !os.IsNotExist(aerr) {
				return aerr
			}
			if ag == nil {
				ag = &AgentState{
					SchemaVersion: SchemaVersion,
					Name:          rec.Agent,
					Meta:          map[string]any{},
				}
			}
			merged := map[string]any{}
			for k, v := range rec.Meta {
				merged[k] = v
			}
			for k, v := range ag.Meta {
				merged[k] = v
			}
			rec.Meta = merged
			rec.PendingHandoff = ag.PendingHandoff

			ag.State = "running"
			ag.ActiveIdentityID = rec.ID
			ag.RootPID = rec.RootPID
			ag.RootProcStart = rec.RootProcStart
			if rec.HerdrTerminal != "" {
				ag.Runtime = "herdr"
				ag.HerdrTerminal = rec.HerdrTerminal
			} else if ag.Runtime == "" {
				ag.Runtime = "direct"
			}
			ag.Harness = rec.Harness
			ag.Profile = rec.Profile
			ag.CWD = rec.CWD
			ag.Meta = merged
			ag.UpdatedAt = nowStr
			if err := writeJSON0600(ap, ag); err != nil {
				return err
			}
		}
		return writeJSON0600(s.identityPath(rec.ID), rec)
	})
	if err != nil {
		return nil, "", err
	}
	return rec, rawToken, nil
}

// GetAgentState returns the persistent runtime state for `<name>`, or (nil, nil) if none exists.
func (s *Store) GetAgentState(name string) (*AgentState, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, nil
	}
	var out *AgentState
	err := s.withLock(func() error {
		ag, err := readAgentStateFile(s.agentStatePath(name))
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		out = ag
		return nil
	})
	return out, err
}

// ListAgentStates returns all persistent agent runtime records from `<stateDir>/agents/*.json`.
func (s *Store) ListAgentStates() ([]*AgentState, error) {
	var out []*AgentState
	err := s.withLock(func() error {
		entries, err := os.ReadDir(s.agentsDir())
		if err != nil {
			if os.IsNotExist(err) {
				return nil
			}
			return err
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
				continue
			}
			ag, err := readAgentStateFile(filepath.Join(s.agentsDir(), e.Name()))
			if err == nil && ag != nil {
				out = append(out, ag)
			}
		}
		return nil
	})
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, err
}

// UpsertAgentState atomically modifies or creates `agents/<name>.json` under the store flock.
func (s *Store) UpsertAgentState(name string, mutate func(ag *AgentState) error) (*AgentState, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, fmt.Errorf("agent name is required")
	}
	var res *AgentState
	err := s.withLock(func() error {
		ap := s.agentStatePath(name)
		ag, err := readAgentStateFile(ap)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		if ag == nil {
			ag = &AgentState{
				SchemaVersion: SchemaVersion,
				Name:          name,
				State:         "stopped",
				Meta:          map[string]any{},
			}
		}
		if ag.Meta == nil {
			ag.Meta = map[string]any{}
		}
		if err := mutate(ag); err != nil {
			return err
		}
		ag.SchemaVersion = SchemaVersion
		ag.Name = name
		ag.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
		if err := writeJSON0600(ap, ag); err != nil {
			return err
		}
		res = ag
		return nil
	})
	return res, err
}

// DeleteAgentState removes `agents/<name>.json` (used by `liv agent rm --purge-state`).
func (s *Store) DeleteAgentState(name string) error {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil
	}
	return s.withLock(func() error {
		err := os.Remove(s.agentStatePath(name))
		if os.IsNotExist(err) {
			return nil
		}
		return err
	})
}

// WriteAgentHandoff writes an operator-provided migration handoff markdown file for `<name>`
// and records its path in `agents/<name>.json` (`pending_handoff`) for one-shot SessionStart injection.
func (s *Store) WriteAgentHandoff(name, content string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", fmt.Errorf("agent name is required")
	}
	if len(content) > MaxDocBytes {
		return "", fmt.Errorf("handoff exceeds max size (%d bytes)", MaxDocBytes)
	}
	var outPath string
	err := s.withLock(func() error {
		p := filepath.Join(s.handoffsDir(), name+"-pending.md")
		if err := atomicWriteFile0600(p, []byte(content)); err != nil {
			return err
		}
		ap := s.agentStatePath(name)
		ag, err := readAgentStateFile(ap)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		if ag == nil {
			ag = &AgentState{
				SchemaVersion: SchemaVersion,
				Name:          name,
				State:         "stopped",
				Meta:          map[string]any{},
			}
		}
		ag.PendingHandoff = p
		ag.UpdatedAt = time.Now().UTC().Format(time.RFC3339)
		if err := writeJSON0600(ap, ag); err != nil {
			return err
		}
		outPath = p
		return nil
	})
	return outPath, err
}

// ArchiveAgentSession archives the active session into `agents/<name>.json`'s `sessions[]`
// history (optionally copying any pending handoff into a timestamped archive file) and clears
// `active_session_id` so the next launch starts a fresh session under the same agent identity.
func (s *Store) ArchiveAgentSession(name, reason string) (*AgentState, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, fmt.Errorf("agent name is required")
	}
	var res *AgentState
	err := s.withLock(func() error {
		ap := s.agentStatePath(name)
		ag, err := readAgentStateFile(ap)
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		if ag == nil {
			ag = &AgentState{
				SchemaVersion: SchemaVersion,
				Name:          name,
				State:         "stopped",
				Meta:          map[string]any{},
			}
		}
		now := time.Now().UTC()
		nowStr := now.Format(time.RFC3339)
		archivedHandoff := ""
		if ag.PendingHandoff != "" {
			if b, rerr := os.ReadFile(ag.PendingHandoff); rerr == nil && len(b) > 0 {
				archPath := filepath.Join(s.handoffsDir(), fmt.Sprintf("%s-%s.md", name, now.Format("20060102T150405Z")))
				if werr := atomicWriteFile0600(archPath, b); werr == nil {
					archivedHandoff = archPath
				}
			}
		}
		if ag.ActiveSessionID != "" || ag.ActiveIdentityID != "" {
			startedAt := ag.UpdatedAt
			if ag.ActiveIdentityID != "" {
				if rec, rerr := readRecordFile(s.identityPath(ag.ActiveIdentityID)); rerr == nil && rec != nil {
					if rec.CreatedAt != "" {
						startedAt = rec.CreatedAt
					}
					rec.State = "closed"
					rec.UpdatedAt = nowStr
					_ = writeJSON0600(s.identityPath(rec.ID), rec)
				}
			}
			ag.Sessions = append(ag.Sessions, SessionArchive{
				IdentityID:  ag.ActiveIdentityID,
				SessionID:   ag.ActiveSessionID,
				Harness:     ag.Harness,
				CWD:         ag.CWD,
				StartedAt:   startedAt,
				EndedAt:     nowStr,
				Reason:      reason,
				HandoffPath: archivedHandoff,
			})
		}
		ag.State = "stopped"
		ag.ActiveIdentityID = ""
		ag.ActiveSessionID = ""
		ag.RootPID = 0
		ag.RootProcStart = ""
		ag.UpdatedAt = nowStr
		if err := writeJSON0600(ap, ag); err != nil {
			return err
		}
		res = ag
		return nil
	})
	return res, err
}

func (s *Store) verifyUnlocked(id, token string, opts VerifyOptions) (*Record, error) {
	id = strings.TrimSpace(id)
	token = strings.TrimSpace(token)
	if id == "" || token == "" {
		return nil, fmt.Errorf("not running inside a verified livery identity (%s / %s missing)", EnvIdentityID, EnvIdentityToken)
	}
	if err := ValidateID(id); err != nil {
		return nil, err
	}
	rec, err := readRecordFile(s.identityPath(id))
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("unknown livery identity %q", id)
		}
		return nil, err
	}
	if rec.State == "closed" {
		return nil, fmt.Errorf("livery identity %q is closed", id)
	}
	gotHash := sha256Hex(token)
	if len(gotHash) != len(rec.TokenSHA256) || subtle.ConstantTimeCompare([]byte(gotHash), []byte(rec.TokenSHA256)) != 1 {
		return nil, fmt.Errorf("livery identity token verification failed for %q", id)
	}

	callerTerm := strings.TrimSpace(opts.HerdrTerminal)
	if callerTerm == "" {
		callerTerm = strings.TrimSpace(os.Getenv("HC_TERMINAL_ID"))
	}
	if rec.HerdrTerminal != "" && callerTerm != "" && rec.HerdrTerminal != callerTerm {
		return nil, fmt.Errorf("livery identity %q is bound to Herdr terminal %q, not %q", id, rec.HerdrTerminal, callerTerm)
	}

	if !opts.SkipPIDCheck && rec.RootPID > 0 {
		callerPID := opts.CallerPID
		if callerPID <= 0 {
			callerPID = os.Getpid()
		}
		if !IsAncestorPID(callerPID, rec.RootPID, rec.RootProcStart) {
			return nil, fmt.Errorf("caller pid %d is not a descendant of identity root pid %d", callerPID, rec.RootPID)
		}
	}

	// For persistent agents, pull latest PendingHandoff / Meta from AgentState if present.
	if rec.Kind == "persistent" && rec.Agent != "" {
		if ag, err := readAgentStateFile(s.agentStatePath(rec.Agent)); err == nil && ag != nil {
			if ag.PendingHandoff != "" && rec.PendingHandoff == "" {
				rec.PendingHandoff = ag.PendingHandoff
			}
		}
	}

	return rec, nil
}

// Verify checks token hash, Herdr terminal binding, and process ancestry.
func (s *Store) Verify(id, token string, opts VerifyOptions) (*Record, error) {
	var rec *Record
	err := s.withLock(func() error {
		var verr error
		rec, verr = s.verifyUnlocked(id, token, opts)
		return verr
	})
	return rec, err
}

// VerifyEnv verifies the current process's LIVERY_IDENTITY_ID / LIVERY_IDENTITY_TOKEN environment.
func (s *Store) VerifyEnv(opts VerifyOptions) (*Record, string, string, error) {
	id := strings.TrimSpace(os.Getenv(EnvIdentityID))
	token := strings.TrimSpace(os.Getenv(EnvIdentityToken))
	rec, err := s.Verify(id, token, opts)
	return rec, id, token, err
}

func nowRFC3339(fn func() time.Time) string {
	if fn == nil {
		fn = time.Now
	}
	return fn().UTC().Format(time.RFC3339)
}

func (s *Store) MetaSet(id, token, key string, val any, opts VerifyOptions) (*Record, error) {
	if err := ValidateMetaKey(key); err != nil {
		return nil, err
	}
	if err := ValidateMetaValue(key, val); err != nil {
		return nil, err
	}
	var updated *Record
	err := s.withLock(func() error {
		rec, err := s.verifyUnlocked(id, token, opts)
		if err != nil {
			return err
		}
		rec.Meta[key] = val
		if err := ValidateMetaMapSize(rec.Meta); err != nil {
			return err
		}
		nowStr := nowRFC3339(opts.Now)
		rec.LastInjectSHA = ""
		rec.UpdatedAt = nowStr
		if err := writeJSON0600(s.identityPath(rec.ID), rec); err != nil {
			return err
		}
		if rec.Kind == "persistent" && rec.Agent != "" {
			ap := s.agentStatePath(rec.Agent)
			if ag, err := readAgentStateFile(ap); err == nil && ag != nil {
				ag.Meta[key] = val
				ag.UpdatedAt = nowStr
				_ = writeJSON0600(ap, ag)
			}
		}
		updated = rec
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !opts.SkipHerdrSync {
		term := updated.HerdrTerminal
		if term == "" {
			term = strings.TrimSpace(os.Getenv("HC_TERMINAL_ID"))
		}
		if term != "" {
			SyncHerdrMetaLabel(term, key, val)
		}
	}
	return updated, nil
}

func (s *Store) MetaUnset(id, token, key string, opts VerifyOptions) (*Record, error) {
	if err := ValidateMetaKey(key); err != nil {
		return nil, err
	}
	var updated *Record
	err := s.withLock(func() error {
		rec, err := s.verifyUnlocked(id, token, opts)
		if err != nil {
			return err
		}
		delete(rec.Meta, key)
		nowStr := nowRFC3339(opts.Now)
		rec.LastInjectSHA = ""
		rec.UpdatedAt = nowStr
		if err := writeJSON0600(s.identityPath(rec.ID), rec); err != nil {
			return err
		}
		if rec.Kind == "persistent" && rec.Agent != "" {
			ap := s.agentStatePath(rec.Agent)
			if ag, err := readAgentStateFile(ap); err == nil && ag != nil {
				delete(ag.Meta, key)
				ag.UpdatedAt = nowStr
				_ = writeJSON0600(ap, ag)
			}
		}
		updated = rec
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !opts.SkipHerdrSync {
		term := updated.HerdrTerminal
		if term == "" {
			term = strings.TrimSpace(os.Getenv("HC_TERMINAL_ID"))
		}
		if term != "" {
			SyncHerdrMetaLabel(term, key, nil)
		}
	}
	return updated, nil
}

func (s *Store) BindSession(id, token, sessionID, cwd string, opts VerifyOptions) (*Record, error) {
	sessionID = strings.TrimSpace(sessionID)
	cwd = strings.TrimSpace(cwd)
	var updated *Record
	err := s.withLock(func() error {
		rec, err := s.verifyUnlocked(id, token, opts)
		if err != nil {
			return err
		}
		changed := false
		nowStr := nowRFC3339(opts.Now)
		if sessionID != "" && rec.SessionID != sessionID {
			rec.SessionID = sessionID
			rec.SessionBoundAt = nowStr
			changed = true
		}
		if cwd != "" && rec.CWD == "" {
			rec.CWD = cwd
			changed = true
		}
		if changed {
			rec.UpdatedAt = nowStr
			if err := writeJSON0600(s.identityPath(rec.ID), rec); err != nil {
				return err
			}
			if rec.Kind == "persistent" && rec.Agent != "" && sessionID != "" {
				ap := s.agentStatePath(rec.Agent)
				if ag, err := readAgentStateFile(ap); err == nil && ag != nil {
					ag.ActiveSessionID = sessionID
					ag.UpdatedAt = nowStr
					_ = writeJSON0600(ap, ag)
				}
			}
		}
		updated = rec
		return nil
	})
	return updated, err
}

func (s *Store) UpdateInjectSHA(id, token, sha string, clearHandoff bool, opts VerifyOptions) error {
	return s.withLock(func() error {
		rec, err := s.verifyUnlocked(id, token, opts)
		if err != nil {
			return err
		}
		nowStr := nowRFC3339(opts.Now)
		rec.LastInjectSHA = sha
		rec.LastInjectAt = nowStr
		if clearHandoff {
			rec.PendingHandoff = ""
		}
		rec.UpdatedAt = nowStr
		if err := writeJSON0600(s.identityPath(rec.ID), rec); err != nil {
			return err
		}
		if clearHandoff && rec.Kind == "persistent" && rec.Agent != "" {
			ap := s.agentStatePath(rec.Agent)
			if ag, err := readAgentStateFile(ap); err == nil && ag != nil {
				ag.PendingHandoff = ""
				ag.UpdatedAt = nowStr
				_ = writeJSON0600(ap, ag)
			}
		}
		return nil
	})
}

func (s *Store) WriteHandoff(id, token, content string, opts VerifyOptions) (string, error) {
	if len(content) > MaxDocBytes {
		return "", fmt.Errorf("handoff exceeds max size (%d bytes)", MaxDocBytes)
	}
	var outPath string
	err := s.withLock(func() error {
		rec, err := s.verifyUnlocked(id, token, opts)
		if err != nil {
			return err
		}
		stem := rec.ID
		if rec.Kind == "persistent" && rec.Agent != "" {
			stem = rec.Agent
		}
		p := filepath.Join(s.handoffsDir(), stem+"-pending.md")
		if err := atomicWriteFile0600(p, []byte(content)); err != nil {
			return err
		}
		nowStr := nowRFC3339(opts.Now)
		rec.PendingHandoff = p
		rec.UpdatedAt = nowStr
		if err := writeJSON0600(s.identityPath(rec.ID), rec); err != nil {
			return err
		}
		if rec.Kind == "persistent" && rec.Agent != "" {
			ap := s.agentStatePath(rec.Agent)
			if ag, err := readAgentStateFile(ap); err == nil && ag != nil {
				ag.PendingHandoff = p
				ag.UpdatedAt = nowStr
				_ = writeJSON0600(ap, ag)
			}
		}
		outPath = p
		return nil
	})
	return outPath, err
}

func (s *Store) ReadHandoff(id, token string, last bool, opts VerifyOptions) (string, string, error) {
	var p, content string
	err := s.withLock(func() error {
		rec, err := s.verifyUnlocked(id, token, opts)
		if err != nil {
			return err
		}
		if !last {
			p = rec.PendingHandoff
			if p == "" && rec.Kind == "persistent" && rec.Agent != "" {
				if ag, aerr := readAgentStateFile(s.agentStatePath(rec.Agent)); aerr == nil && ag != nil {
					p = ag.PendingHandoff
				}
			}
		} else if rec.Kind == "persistent" && rec.Agent != "" {
			if ag, aerr := readAgentStateFile(s.agentStatePath(rec.Agent)); aerr == nil && ag != nil {
				for i := len(ag.Sessions) - 1; i >= 0; i-- {
					if ag.Sessions[i].HandoffPath != "" {
						p = ag.Sessions[i].HandoffPath
						break
					}
				}
			}
		}
		if p == "" {
			return nil
		}
		b, rerr := os.ReadFile(p)
		if rerr != nil {
			if os.IsNotExist(rerr) {
				p = ""
				return nil
			}
			return rerr
		}
		content = string(b)
		return nil
	})
	return p, content, err
}

func (s *Store) ClearHandoff(id, token string, opts VerifyOptions) error {
	return s.withLock(func() error {
		rec, err := s.verifyUnlocked(id, token, opts)
		if err != nil {
			return err
		}
		nowStr := nowRFC3339(opts.Now)
		rec.PendingHandoff = ""
		rec.UpdatedAt = nowStr
		if err := writeJSON0600(s.identityPath(rec.ID), rec); err != nil {
			return err
		}
		if rec.Kind == "persistent" && rec.Agent != "" {
			ap := s.agentStatePath(rec.Agent)
			if ag, err := readAgentStateFile(ap); err == nil && ag != nil {
				ag.PendingHandoff = ""
				ag.UpdatedAt = nowStr
				_ = writeJSON0600(ap, ag)
			}
		}
		return nil
	})
}

// SyncHerdrMetaLabel best-effort updates a Herdr terminal label (`livery.meta.<key>=<val>`).
// Never fails the caller if `hc` is absent or the Herdr daemon is unreachable.
func SyncHerdrMetaLabel(terminalID, key string, val any) {
	terminalID = strings.TrimSpace(terminalID)
	if terminalID == "" || key == "" {
		return
	}
	hcBin, err := exec.LookPath("hc")
	if err != nil {
		return
	}
	valStr := formatCompactLabelValue(val)
	if len(valStr) > 120 {
		valStr = valStr[:120]
	}
	args := []string{"label", terminalID, "livery.meta." + key + "=" + valStr}
	if key == "hyphae.handle" {
		args = append(args, "hyphae.handle="+valStr)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = exec.CommandContext(ctx, hcBin, args...).Run()
}

// SyncHerdrLaunchLabels best-effort sets livery.id, livery.roles, livery.agent, and livery.meta.* labels.
func SyncHerdrLaunchLabels(rec *Record) {
	if rec == nil || strings.TrimSpace(rec.HerdrTerminal) == "" {
		return
	}
	hcBin, err := exec.LookPath("hc")
	if err != nil {
		return
	}
	args := []string{"label", rec.HerdrTerminal, "livery.id=" + rec.ID}
	if rec.Agent != "" {
		args = append(args, "livery.agent="+rec.Agent)
	}
	if len(rec.Roles) > 0 {
		args = append(args, "livery.roles="+strings.Join(rec.Roles, ","))
	}
	var keys []string
	for k := range rec.Meta {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		v := formatCompactLabelValue(rec.Meta[k])
		if len(v) > 120 {
			v = v[:120]
		}
		args = append(args, "livery.meta."+k+"="+v)
		if k == "hyphae.handle" && v != "" {
			args = append(args, "hyphae.handle="+v)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = exec.CommandContext(ctx, hcBin, args...).Run()
}

func formatCompactLabelValue(val any) string {
	if val == nil {
		return ""
	}
	switch x := val.(type) {
	case string:
		return strings.TrimSpace(x)
	case []string:
		return strings.Join(x, ",")
	case []any:
		parts := make([]string, 0, len(x))
		for _, el := range x {
			parts = append(parts, fmt.Sprint(el))
		}
		return strings.Join(parts, ",")
	default:
		b, err := json.Marshal(x)
		if err != nil {
			return fmt.Sprint(x)
		}
		return string(b)
	}
}
