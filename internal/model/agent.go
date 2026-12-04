package model

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

var (
	agentNameRe = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
	agentRoleRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._/-]{0,63}$`)

	// ReservedAgentNames lists top-level CLI subcommands and harness names that cannot be
	// used as declarative `agents/<name>.toml` names (prevents `liv <name>` collisions).
	ReservedAgentNames = map[string]bool{
		// Harness names & aliases
		"claude":      true,
		"codex":       true,
		"opencode":    true,
		"openclaw":    true,
		"agy":         true,
		"antigravity": true,
		// Built-in top-level CLI commands & flags
		"help":           true,
		"version":        true,
		"id":             true,
		"agent":          true,
		"agents":         true,
		"hook":           true,
		"ui":             true,
		"plan":           true,
		"sync":           true,
		"pull":           true,
		"check":          true,
		"doctor":         true,
		"ctx":            true,
		"source":         true,
		"profile":        true,
		"secret":         true,
		"secrets":        true,
		"env":            true,
		"update":         true,
		"apps":           true,
		"run":            true,
		"ls":             true,
		"list":           true,
		"_remote":        true,
		"_agent":         true,
		"_secret-helper": true,
		"secret-helper":  true,
	}

	reservedAgentMetaKeys = map[string]bool{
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

// AgentSharedPath describes an explicit non-Git shared directory mount for an agent workspace.
type AgentSharedPath struct {
	Path  string `json:"path"`
	Mode  string `json:"mode,omitempty"` // "ro" | "rw-group"
	Group string `json:"group,omitempty"`
}

// AgentWorkspaceSpec configures optional workspace isolation / Git cloning settings.
type AgentWorkspaceSpec struct {
	Mode            string            `json:"mode,omitempty"` // "isolated" | "shared"
	GitRemote       string            `json:"git_remote,omitempty"`
	Branch          string            `json:"branch,omitempty"`
	ReferenceMirror string            `json:"reference_mirror,omitempty"`
	GitUserName     string            `json:"git_user_name,omitempty"`
	GitUserEmail    string            `json:"git_user_email,omitempty"`
	SharedPaths     []AgentSharedPath `json:"shared_paths,omitempty"`
}

// AgentProvisionSpec holds optional OS-user provisioning metadata for Phase 3 (`liv agent provision`).
type AgentProvisionSpec struct {
	OSUser        string `json:"os_user,omitempty"`
	Host          string `json:"host,omitempty"`
	UID           int    `json:"uid,omitempty"`
	Home          string `json:"home,omitempty"`
	HerdrMachine  string `json:"herdr_machine,omitempty"`
	SecretBackend string `json:"secret_backend,omitempty"`
}

// AgentSpec represents a declarative persistent agent from `agents/<name>.toml`.
type AgentSpec struct {
	Name        string             `json:"name"`
	Description string             `json:"description,omitempty"`
	Target      string             `json:"target,omitempty"`
	Harness     string             `json:"harness"`
	Profile     string             `json:"profile,omitempty"`
	CWD         string             `json:"cwd,omitempty"`
	Roles       []string           `json:"roles,omitempty"`
	Args        []string           `json:"args,omitempty"`
	DocPaths    []string           `json:"doc_paths,omitempty"`
	Meta        map[string]any     `json:"meta,omitempty"`
	Workspace   AgentWorkspaceSpec `json:"workspace,omitempty"`
	Provision   AgentProvisionSpec `json:"provision,omitempty"`
	Path        string             `json:"path,omitempty"`
	Source      string             `json:"source,omitempty"`
	Locked      bool               `json:"locked,omitempty"`
	Raw         map[string]any     `json:"-"`
}

// ValidateAgentName enforces `^[a-z][a-z0-9_-]{0,31}$` and blocks reserved CLI/harness names.
func ValidateAgentName(name string) error {
	name = strings.TrimSpace(name)
	if !agentNameRe.MatchString(name) {
		return Errf("invalid agent name %q (must match ^[a-z][a-z0-9_-]{0,31}$)", name)
	}
	if ReservedAgentNames[name] {
		return Errf("agent name %q is reserved by a built-in liv command or harness", name)
	}
	return nil
}

// InstalledAgentsDir returns the synced per-host directory where `liv sync` places agent specs.
func InstalledAgentsDir() string {
	return filepath.Join(DefaultDataHome(), "agents")
}

func parseAgentSpecMap(path, stem string, data map[string]any, sourceName string, locked bool) (*AgentSpec, error) {
	name := strings.TrimSpace(asString(data, "name", stem))
	if name != stem {
		return nil, Errf("%s: name %q does not match the file name", path, name)
	}
	harness := strings.ToLower(strings.TrimSpace(asString(data, "harness", "")))
	if harness == "antigravity" {
		harness = "agy"
	}
	meta := map[string]any{}
	if m, ok := data["meta"].(map[string]any); ok {
		for k, v := range m {
			meta[k] = v
		}
	}
	var ws AgentWorkspaceSpec
	if wm, ok := data["workspace"].(map[string]any); ok {
		ws = AgentWorkspaceSpec{
			Mode:            strings.TrimSpace(asString(wm, "mode", "")),
			GitRemote:       strings.TrimSpace(asString(wm, "git_remote", "")),
			Branch:          strings.TrimSpace(asString(wm, "branch", "")),
			ReferenceMirror: strings.TrimSpace(asString(wm, "reference_mirror", "")),
			GitUserName:     strings.TrimSpace(asString(wm, "git_user_name", "")),
			GitUserEmail:    strings.TrimSpace(asString(wm, "git_user_email", "")),
		}
		if rawSP, ok := wm["shared_paths"].([]any); ok {
			for _, el := range rawSP {
				if sm, ok := el.(map[string]any); ok {
					ws.SharedPaths = append(ws.SharedPaths, AgentSharedPath{
						Path:  strings.TrimSpace(asString(sm, "path", "")),
						Mode:  strings.TrimSpace(asString(sm, "mode", "")),
						Group: strings.TrimSpace(asString(sm, "group", "")),
					})
				}
			}
		}
	}
	var prov AgentProvisionSpec
	if pm, ok := data["provision"].(map[string]any); ok {
		prov = AgentProvisionSpec{
			OSUser:        strings.TrimSpace(asString(pm, "os_user", "")),
			Host:          strings.TrimSpace(asString(pm, "host", "")),
			UID:           asInt(pm, "uid", 0),
			Home:          strings.TrimSpace(asString(pm, "home", "")),
			HerdrMachine:  strings.TrimSpace(asString(pm, "herdr_machine", "")),
			SecretBackend: strings.TrimSpace(asString(pm, "secret_backend", "")),
		}
	}
	return &AgentSpec{
		Name:        name,
		Description: strings.TrimSpace(asString(data, "description", "")),
		Target:      strings.TrimSpace(asString(data, "target", "")),
		Harness:     harness,
		Profile:     strings.TrimSpace(asString(data, "profile", "")),
		CWD:         strings.TrimSpace(asString(data, "cwd", "")),
		Roles:       asStringSlice(data, "roles"),
		Args:        asStringSlice(data, "args"),
		DocPaths:    asStringSlice(data, "doc_paths"),
		Meta:        meta,
		Workspace:   ws,
		Provision:   prov,
		Path:        path,
		Source:      sourceName,
		Locked:      locked,
		Raw:         data,
	}, nil
}

func (r *Repo) loadAgentsFromDir(root, sourceName string, lockedPatterns []string) error {
	dir := filepath.Join(root, "agents")
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".toml") {
			continue
		}
		p := filepath.Join(dir, e.Name())
		stem := strings.TrimSuffix(e.Name(), ".toml")
		data, err := LoadTOMLMap(p)
		if err != nil {
			return err
		}
		locked := sourceName != "" && (asBool(data, "locked", false) || MatchLockedPattern(lockedPatterns, "agent", stem))
		if existing, exists := r.Agents[stem]; exists && existing.Locked {
			if sourceName == "" {
				r.LockedOverrides = append(r.LockedOverrides, fmt.Sprintf("agents/%s.toml: cannot override locked agent %q from source %q", stem, stem, existing.Source))
			}
			continue
		}
		spec, err := parseAgentSpecMap(p, stem, data, sourceName, locked)
		if err != nil {
			return err
		}
		r.Agents[spec.Name] = spec
	}
	return nil
}

func (r *Repo) loadAgents() error {
	for _, src := range r.Sources {
		if !src.Available {
			continue
		}
		if err := r.loadAgentsFromDir(src.LocalPath, src.Spec.Name, src.Locked); err != nil {
			return err
		}
	}
	return r.loadAgentsFromDir(r.Root, "", nil)
}

func loadAgentsStandaloneDir(dir string, into map[string]*AgentSpec) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".toml") {
			continue
		}
		p := filepath.Join(dir, e.Name())
		stem := strings.TrimSuffix(e.Name(), ".toml")
		data, err := LoadTOMLMap(p)
		if err != nil {
			continue
		}
		spec, err := parseAgentSpecMap(p, stem, data, "", false)
		if err != nil {
			continue
		}
		into[spec.Name] = spec
	}
}

// LoadAllAgents returns all known declarative agents from the synced local directory
// (~/.local/share/livery/agents/) overlaid by the active Livery repo (when present).
// Works cleanly on target hosts even without a full Livery control-plane repo.
func LoadAllAgents(repoRoot string) map[string]*AgentSpec {
	out := map[string]*AgentSpec{}
	loadAgentsStandaloneDir(InstalledAgentsDir(), out)
	if strings.TrimSpace(repoRoot) != "" {
		if repo, err := LoadRepo(repoRoot); err == nil {
			for k, v := range repo.Agents {
				out[k] = v
			}
		} else {
			loadAgentsStandaloneDir(filepath.Join(repoRoot, "agents"), out)
		}
	}
	return out
}

// FindAgentSpec resolves one declarative agent by name from repo or synced local dir.
func FindAgentSpec(repoRoot, name string) (*AgentSpec, bool) {
	name = strings.TrimSpace(name)
	if name == "" || !agentNameRe.MatchString(name) {
		return nil, false
	}
	if strings.TrimSpace(repoRoot) != "" {
		p := filepath.Join(repoRoot, "agents", name+".toml")
		if data, err := LoadTOMLMap(p); err == nil {
			if spec, err := parseAgentSpecMap(p, name, data, "", false); err == nil {
				return spec, true
			}
		}
	}
	p := filepath.Join(InstalledAgentsDir(), name+".toml")
	if data, err := LoadTOMLMap(p); err == nil {
		if spec, err := parseAgentSpecMap(p, name, data, "", false); err == nil {
			return spec, true
		}
	}
	if strings.TrimSpace(repoRoot) != "" {
		if all := LoadAllAgents(repoRoot); all[name] != nil {
			return all[name], true
		}
	}
	return nil, false
}

// FormatAgentSpecTOML renders an AgentSpec cleanly as deterministic TOML.
func FormatAgentSpecTOML(spec *AgentSpec) string {
	var b strings.Builder
	b.WriteString("name = " + TomlScalar(spec.Name) + "\n")
	if spec.Description != "" {
		b.WriteString("description = " + TomlScalar(spec.Description) + "\n")
	}
	if spec.Target != "" {
		b.WriteString("target = " + TomlScalar(spec.Target) + "\n")
	}
	b.WriteString("harness = " + TomlScalar(spec.Harness) + "\n")
	if spec.Profile != "" {
		b.WriteString("profile = " + TomlScalar(spec.Profile) + "\n")
	}
	if spec.CWD != "" {
		b.WriteString("cwd = " + TomlScalar(spec.CWD) + "\n")
	}
	if len(spec.Roles) > 0 {
		b.WriteString("roles = " + TomlScalar(spec.Roles) + "\n")
	}
	if len(spec.Args) > 0 {
		b.WriteString("args = " + TomlScalar(spec.Args) + "\n")
	}
	if len(spec.DocPaths) > 0 {
		b.WriteString("doc_paths = " + TomlScalar(spec.DocPaths) + "\n")
	}

	ws := spec.Workspace
	if ws.Mode != "" || ws.GitRemote != "" || ws.Branch != "" || ws.ReferenceMirror != "" || ws.GitUserName != "" || ws.GitUserEmail != "" || len(ws.SharedPaths) > 0 {
		b.WriteString("\n[workspace]\n")
		if ws.Mode != "" {
			b.WriteString("mode = " + TomlScalar(ws.Mode) + "\n")
		}
		if ws.GitRemote != "" {
			b.WriteString("git_remote = " + TomlScalar(ws.GitRemote) + "\n")
		}
		if ws.Branch != "" {
			b.WriteString("branch = " + TomlScalar(ws.Branch) + "\n")
		}
		if ws.ReferenceMirror != "" {
			b.WriteString("reference_mirror = " + TomlScalar(ws.ReferenceMirror) + "\n")
		}
		if ws.GitUserName != "" {
			b.WriteString("git_user_name = " + TomlScalar(ws.GitUserName) + "\n")
		}
		if ws.GitUserEmail != "" {
			b.WriteString("git_user_email = " + TomlScalar(ws.GitUserEmail) + "\n")
		}
		for _, sp := range ws.SharedPaths {
			b.WriteString("\n[[workspace.shared_paths]]\n")
			b.WriteString("path = " + TomlScalar(sp.Path) + "\n")
			if sp.Mode != "" {
				b.WriteString("mode = " + TomlScalar(sp.Mode) + "\n")
			}
			if sp.Group != "" {
				b.WriteString("group = " + TomlScalar(sp.Group) + "\n")
			}
		}
	}

	pr := spec.Provision
	if pr.OSUser != "" || pr.Host != "" || pr.UID > 0 || pr.Home != "" || pr.HerdrMachine != "" || pr.SecretBackend != "" {
		b.WriteString("\n[provision]\n")
		if pr.OSUser != "" {
			b.WriteString("os_user = " + TomlScalar(pr.OSUser) + "\n")
		}
		if pr.Host != "" {
			b.WriteString("host = " + TomlScalar(pr.Host) + "\n")
		}
		if pr.UID > 0 {
			b.WriteString("uid = " + TomlScalar(pr.UID) + "\n")
		}
		if pr.Home != "" {
			b.WriteString("home = " + TomlScalar(pr.Home) + "\n")
		}
		if pr.HerdrMachine != "" {
			b.WriteString("herdr_machine = " + TomlScalar(pr.HerdrMachine) + "\n")
		}
		if pr.SecretBackend != "" {
			b.WriteString("secret_backend = " + TomlScalar(pr.SecretBackend) + "\n")
		}
	}

	if len(spec.Meta) > 0 {
		b.WriteString("\n[meta]\n")
		keys := make([]string, 0, len(spec.Meta))
		for k := range spec.Meta {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			b.WriteString(TomlKey(k) + " = " + TomlScalar(spec.Meta[k]) + "\n")
		}
	}
	return b.String()
}

// WriteAgentSpec writes `<repoRoot>/agents/<name>.toml` (falling back to InstalledAgentsDir when repoRoot is empty).
func WriteAgentSpec(repoRoot string, spec *AgentSpec) (string, error) {
	if err := ValidateAgentName(spec.Name); err != nil {
		return "", err
	}
	if !containsStr(Harnesses, spec.Harness) {
		return "", Errf("invalid harness %q (must be one of %v)", spec.Harness, Harnesses)
	}
	dir := InstalledAgentsDir()
	if strings.TrimSpace(repoRoot) != "" {
		dir = filepath.Join(repoRoot, "agents")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	p := filepath.Join(dir, spec.Name+".toml")
	content := FormatAgentSpecTOML(spec)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		return "", err
	}
	spec.Path = p
	return p, nil
}

// RemoveAgentSpec removes `agents/<name>.toml` from repoRoot (or InstalledAgentsDir if repoRoot is empty).
func RemoveAgentSpec(repoRoot, name string) (string, error) {
	if err := ValidateAgentName(name); err != nil {
		return "", err
	}
	dir := InstalledAgentsDir()
	if strings.TrimSpace(repoRoot) != "" {
		dir = filepath.Join(repoRoot, "agents")
	}
	p := filepath.Join(dir, name+".toml")
	if err := os.Remove(p); err != nil {
		return "", err
	}
	return p, nil
}
