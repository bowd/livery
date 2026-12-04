package model

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
)

// ContextEntry represents one named control-plane repository in contexts.toml.
type ContextEntry struct {
	Name        string `toml:"-" json:"name"`
	Repo        string `toml:"repo" json:"repo"`
	Description string `toml:"description,omitempty" json:"description,omitempty"`
}

// ContextsConfig models $XDG_CONFIG_HOME/livery/contexts.toml.
type ContextsConfig struct {
	Current  string                   `toml:"current" json:"current"`
	Contexts map[string]*ContextEntry `toml:"context" json:"context"`
}

// ContextInfo is a resolved view of a configured or implicit context for CLI & UI.
type ContextInfo struct {
	Name        string `json:"name"`
	Repo        string `json:"repo"`
	Resolved    string `json:"resolved,omitempty"`
	Description string `json:"description,omitempty"`
	Exists      bool   `json:"exists"`
	Active      bool   `json:"active"`
	Implicit    bool   `json:"implicit,omitempty"`
}

// DefaultConfigHome returns $XDG_CONFIG_HOME/livery (default ~/.config/livery).
func DefaultConfigHome() string {
	if xdg := strings.TrimSpace(os.Getenv("XDG_CONFIG_HOME")); xdg != "" {
		return filepath.Join(ExpandHome(xdg), "livery")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "livery")
}

// DefaultStateHome returns $XDG_STATE_HOME/livery (default ~/.local/state/livery).
func DefaultStateHome() string {
	if xdg := strings.TrimSpace(os.Getenv("XDG_STATE_HOME")); xdg != "" {
		return filepath.Join(ExpandHome(xdg), "livery")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "state", "livery")
}

// ContextsConfigPath returns the path to contexts.toml.
func ContextsConfigPath() string {
	return filepath.Join(DefaultConfigHome(), "contexts.toml")
}

// ValidateContextName validates a context slug.
func ValidateContextName(name string) error {
	name = strings.TrimSpace(name)
	if !slugRe.MatchString(name) {
		return Errf("invalid context name %q (use letters, digits, ., _, -)", name)
	}
	return nil
}

// LoadContexts reads contexts.toml if present. If the file does not exist, exists is false
// and an empty ContextsConfig is returned with nil error.
func LoadContexts() (cfg *ContextsConfig, exists bool, err error) {
	p := ContextsConfigPath()
	cfg = &ContextsConfig{Contexts: map[string]*ContextEntry{}}
	if _, statErr := os.Stat(p); os.IsNotExist(statErr) {
		return cfg, false, nil
	}
	if _, decErr := toml.DecodeFile(p, cfg); decErr != nil {
		return nil, true, Errf("%s: %v", p, decErr)
	}
	if cfg.Contexts == nil {
		cfg.Contexts = map[string]*ContextEntry{}
	}
	for name, entry := range cfg.Contexts {
		if entry == nil {
			cfg.Contexts[name] = &ContextEntry{Name: name}
			continue
		}
		entry.Name = name
	}
	cfg.Current = strings.TrimSpace(cfg.Current)
	return cfg, true, nil
}

// SaveContexts atomically writes contexts.toml in deterministic TOML format.
func SaveContexts(cfg *ContextsConfig) error {
	if cfg == nil {
		cfg = &ContextsConfig{}
	}
	if cfg.Contexts == nil {
		cfg.Contexts = map[string]*ContextEntry{}
	}
	names := make([]string, 0, len(cfg.Contexts))
	for name, entry := range cfg.Contexts {
		if err := ValidateContextName(name); err != nil {
			return err
		}
		if entry == nil || strings.TrimSpace(entry.Repo) == "" {
			return Errf("context %q requires a non-empty repo path", name)
		}
		names = append(names, name)
	}
	sort.Strings(names)

	var lines []string
	if strings.TrimSpace(cfg.Current) != "" {
		lines = append(lines, fmt.Sprintf("current = %s", TomlScalar(strings.TrimSpace(cfg.Current))))
	}
	for _, name := range names {
		entry := cfg.Contexts[name]
		if len(lines) > 0 {
			lines = append(lines, "")
		}
		lines = append(lines, fmt.Sprintf("[context.%s]", TomlKey(name)))
		lines = append(lines, fmt.Sprintf("repo = %s", TomlScalar(strings.TrimSpace(entry.Repo))))
		if desc := strings.TrimSpace(entry.Description); desc != "" {
			lines = append(lines, fmt.Sprintf("description = %s", TomlScalar(desc)))
		}
	}
	content := strings.Join(lines, "\n") + "\n"
	p := ContextsConfigPath()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	return atomicWriteFile(p, []byte(content))
}

// ResolveContextPath resolves a raw repo path from a ContextEntry to an absolute filesystem path.
func ResolveContextPath(repoPath string) string {
	raw := strings.TrimSpace(repoPath)
	if raw == "" {
		return ""
	}
	abs, err := filepath.Abs(ExpandHome(raw))
	if err != nil {
		return ExpandHome(raw)
	}
	return abs
}

// ResolveContextRepo resolves the active Livery control-plane repository directory with precedence:
//  1. explicitRepo (--repo flag)
//  2. ctxName (-c / --context flag)
//  3. LIVERY_CONTEXT env var
//  4. LIVERY_HOME / LIVERY_REPO env var
//  5. contexts.toml `current` context (when contexts.toml exists)
//  6. Backwards-compatible FindRepoRoot("") fallback (cwd walk -> ~/.local/share/livery -> ~/.config/livery/repo)
func ResolveContextRepo(ctxName, explicitRepo string) (repoRoot string, resolvedCtx string, err error) {
	if strings.TrimSpace(explicitRepo) != "" {
		root, err := FindRepoRoot(explicitRepo)
		if err != nil {
			return "", "", err
		}
		return root, matchContextNameForRepo(root), nil
	}

	wantCtx := strings.TrimSpace(ctxName)
	if wantCtx == "" {
		wantCtx = strings.TrimSpace(os.Getenv("LIVERY_CONTEXT"))
	}

	cfg, exists, cfgErr := LoadContexts()
	if cfgErr != nil {
		return "", "", cfgErr
	}

	if wantCtx != "" {
		entry := cfg.Contexts[wantCtx]
		if entry != nil && strings.TrimSpace(entry.Repo) != "" {
			abs := ResolveContextPath(entry.Repo)
			if !isRepoDir(abs) {
				return "", wantCtx, Errf("context %q repo %s: missing inventory.toml", wantCtx, abs)
			}
			return abs, wantCtx, nil
		}
		// Backwards-compatible implicit "personal" context when contexts.toml does not exist yet
		if wantCtx == "personal" && !exists {
			root, err := FindRepoRoot("")
			if err != nil {
				return "", wantCtx, err
			}
			return root, "personal", nil
		}
		return "", wantCtx, Errf("unknown context %q (add it with `liv ctx add %s <repo-path>`)", wantCtx, wantCtx)
	}

	// Explicit LIVERY_HOME / LIVERY_REPO env override when no explicit context was requested
	for _, envKey := range []string{"LIVERY_HOME", "LIVERY_REPO"} {
		if env := strings.TrimSpace(os.Getenv(envKey)); env != "" {
			abs, _ := filepath.Abs(ExpandHome(env))
			if isRepoDir(abs) {
				return abs, matchContextNameForRepo(abs), nil
			}
		}
	}

	// Active `current` context in contexts.toml
	if exists && cfg.Current != "" {
		entry := cfg.Contexts[cfg.Current]
		if entry == nil || strings.TrimSpace(entry.Repo) == "" {
			return "", cfg.Current, Errf("current context %q is not defined in %s", cfg.Current, ContextsConfigPath())
		}
		abs := ResolveContextPath(entry.Repo)
		if !isRepoDir(abs) {
			return "", cfg.Current, Errf("current context %q repo %s: missing inventory.toml", cfg.Current, abs)
		}
		return abs, cfg.Current, nil
	}

	// Default backwards-compatible lookup (implicit "personal" context)
	root, err := FindRepoRoot("")
	if err != nil {
		return "", "", err
	}
	matched := matchContextNameForRepo(root)
	if matched == "" {
		matched = "personal"
	}
	return root, matched, nil
}

func matchContextNameForRepo(absRoot string) string {
	cfg, exists, err := LoadContexts()
	if err != nil || !exists {
		return ""
	}
	cleanTarget := filepath.Clean(absRoot)
	if cfg.Current != "" {
		if e := cfg.Contexts[cfg.Current]; e != nil && filepath.Clean(ResolveContextPath(e.Repo)) == cleanTarget {
			return cfg.Current
		}
	}
	names := make([]string, 0, len(cfg.Contexts))
	for name := range cfg.Contexts {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		if e := cfg.Contexts[name]; e != nil && filepath.Clean(ResolveContextPath(e.Repo)) == cleanTarget {
			return name
		}
	}
	return ""
}

// ListContextInfos returns all configured contexts (or an implicit personal context if none exist),
// marking the active context and checking whether each repository has inventory.toml.
func ListContextInfos(activeCtx, activeRepo string) (current string, resolvedRepo string, list []ContextInfo, err error) {
	cfg, exists, err := LoadContexts()
	if err != nil {
		return "", "", nil, err
	}

	if activeRepo == "" {
		r, c, rerr := ResolveContextRepo(activeCtx, "")
		if rerr == nil {
			activeRepo = r
			if activeCtx == "" {
				activeCtx = c
			}
		}
	}
	resolvedRepo = activeRepo
	if activeCtx == "" {
		if env := strings.TrimSpace(os.Getenv("LIVERY_CONTEXT")); env != "" {
			activeCtx = env
		} else if exists && cfg.Current != "" {
			activeCtx = cfg.Current
		} else if activeRepo != "" {
			activeCtx = matchContextNameForRepo(activeRepo)
		}
	}

	names := make([]string, 0, len(cfg.Contexts))
	for name := range cfg.Contexts {
		names = append(names, name)
	}
	sort.Strings(names)

	matchedActive := false
	for _, name := range names {
		e := cfg.Contexts[name]
		abs := ResolveContextPath(e.Repo)
		isActive := false
		if activeCtx != "" {
			isActive = (name == activeCtx)
		} else if activeRepo != "" {
			isActive = filepath.Clean(abs) == filepath.Clean(activeRepo)
		}
		if isActive {
			matchedActive = true
			current = name
			if resolvedRepo == "" {
				resolvedRepo = abs
			}
		}
		list = append(list, ContextInfo{
			Name:        name,
			Repo:        e.Repo,
			Resolved:    abs,
			Description: e.Description,
			Exists:      isRepoDir(abs),
			Active:      isActive,
		})
	}

	// If no contexts.toml exists (or active repo is not in contexts.toml), expose implicit "personal"
	if !exists || (!matchedActive && activeRepo != "") {
		impRepo := activeRepo
		if impRepo == "" {
			impRepo = DefaultDataHome()
		}
		impName := "personal"
		if _, taken := cfg.Contexts[impName]; taken && !matchedActive {
			impName = "default"
		}
		if !matchedActive {
			current = impName
		}
		list = append([]ContextInfo{{
			Name:        impName,
			Repo:        impRepo,
			Resolved:    ResolveContextPath(impRepo),
			Description: "Default control plane",
			Exists:      isRepoDir(ResolveContextPath(impRepo)),
			Active:      !matchedActive,
			Implicit:    true,
		}}, list...)
	}

	if current == "" && len(list) > 0 {
		current = list[0].Name
	}
	return current, resolvedRepo, list, nil
}
