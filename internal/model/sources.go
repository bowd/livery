package model

import (
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// SourceSpec declares an upstream catalog/prompt/profile/launcher source in inventory.toml under [sources.<name>].
type SourceSpec struct {
	Name   string   `json:"name"`
	Repo   string   `json:"repo"`
	Branch string   `json:"branch,omitempty"`
	Locked []string `json:"locked,omitempty"`
}

// MountedSource represents a resolved upstream source ready for offline-first read-only mounting.
type MountedSource struct {
	Spec      SourceSpec `json:"spec"`
	Kind      string     `json:"kind"` // "local" | "git"
	LocalPath string     `json:"local_path"`
	Available bool       `json:"available"`
	Warning   string     `json:"warning,omitempty"`
	Commit    string     `json:"commit,omitempty"`
	Locked    []string   `json:"locked,omitempty"`
}

// SourceCacheDir returns the local shallow-clone cache directory for a remote/git source:
// $XDG_STATE_HOME/livery/sources/<name> (default ~/.local/state/livery/sources/<name>).
func SourceCacheDir(name string) string {
	return filepath.Join(DefaultStateHome(), "sources", name)
}

// IsRemoteRepoURL reports whether raw looks like a remote git URL (https://, ssh://, git://, file://, git@host:path).
func IsRemoteRepoURL(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	for _, pref := range []string{"https://", "http://", "ssh://", "git://", "file://"} {
		if strings.HasPrefix(s, pref) {
			return true
		}
	}
	// SCP-style git URL: user@host:org/repo(.git)
	if !strings.HasPrefix(s, "/") && !strings.HasPrefix(s, "~") && !strings.HasPrefix(s, ".") {
		colon := strings.IndexByte(s, ':')
		slash := strings.IndexByte(s, '/')
		if colon > 1 && (slash == -1 || colon < slash) {
			return true
		}
	}
	return false
}

// IsBareGitDir reports whether dir is a bare Git repository on disk.
func IsBareGitDir(dir string) bool {
	if dir == "" {
		return false
	}
	if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
		return false
	}
	if st, err := os.Stat(filepath.Join(dir, "HEAD")); err != nil || st.IsDir() {
		return false
	}
	if st, err := os.Stat(filepath.Join(dir, "objects")); err != nil || !st.IsDir() {
		return false
	}
	if st, err := os.Stat(filepath.Join(dir, "refs")); err != nil || !st.IsDir() {
		return false
	}
	return true
}

// ParseInventorySources extracts sorted [sources.<name>] blocks from a decoded inventory.toml map.
func ParseInventorySources(inv map[string]any) ([]SourceSpec, error) {
	rawSources, ok := inv["sources"].(map[string]any)
	if !ok || len(rawSources) == 0 {
		return nil, nil
	}
	names := make([]string, 0, len(rawSources))
	for k := range rawSources {
		names = append(names, k)
	}
	sort.Strings(names)

	out := make([]SourceSpec, 0, len(names))
	for _, name := range names {
		if !slugRe.MatchString(name) {
			return nil, Errf("inventory.toml: invalid source name %q", name)
		}
		sm, ok := rawSources[name].(map[string]any)
		if !ok || sm == nil {
			return nil, Errf("inventory.toml: [sources.%s] must be a table", name)
		}
		repo := strings.TrimSpace(asString(sm, "repo", ""))
		if repo == "" {
			return nil, Errf("inventory.toml: [sources.%s] missing `repo`", name)
		}
		out = append(out, SourceSpec{
			Name:   name,
			Repo:   repo,
			Branch: strings.TrimSpace(asString(sm, "branch", "")),
			Locked: asStringSlice(sm, "locked"),
		})
	}
	return out, nil
}

// ResolveMountedSources resolves each SourceSpec purely from local disk/cache without touching the network.
func ResolveMountedSources(repoRoot string, specs []SourceSpec) ([]*MountedSource, []string) {
	var sources []*MountedSource
	var warnings []string

	for _, spec := range specs {
		ms := &MountedSource{Spec: spec}
		if IsRemoteRepoURL(spec.Repo) {
			ms.Kind = "git"
			ms.LocalPath = SourceCacheDir(spec.Name)
		} else {
			expanded := ExpandHome(spec.Repo)
			if !filepath.IsAbs(expanded) && repoRoot != "" {
				expanded = filepath.Join(repoRoot, expanded)
			}
			abs, err := filepath.Abs(expanded)
			if err != nil {
				abs = expanded
			}
			if IsBareGitDir(abs) {
				ms.Kind = "git"
				ms.LocalPath = SourceCacheDir(spec.Name)
			} else {
				ms.Kind = "local"
				ms.LocalPath = abs
			}
		}

		if st, err := os.Stat(ms.LocalPath); err == nil && st.IsDir() {
			ms.Available = true
			ms.Commit = localGitShortHead(ms.LocalPath)
			upstreamLocked := loadUpstreamLockedPatterns(ms.LocalPath)
			ms.Locked = mergeUnique(spec.Locked, upstreamLocked)
		} else {
			ms.Available = false
			ms.Locked = append([]string(nil), spec.Locked...)
			if ms.Kind == "git" {
				ms.Warning = fmt.Sprintf("source %q not cached locally yet at %s (run `liv source sync`)", spec.Name, ms.LocalPath)
			} else {
				ms.Warning = fmt.Sprintf("source %q path not found: %s", spec.Name, ms.LocalPath)
			}
			warnings = append(warnings, ms.Warning)
		}
		sources = append(sources, ms)
	}
	return sources, warnings
}

// LoadMountedSources parses [sources.*] from <repoRoot>/inventory.toml and resolves them offline-first.
func LoadMountedSources(repoRoot string) ([]*MountedSource, []string, error) {
	invPath := filepath.Join(repoRoot, "inventory.toml")
	if _, err := os.Stat(invPath); os.IsNotExist(err) {
		return nil, nil, nil
	}
	inv, err := LoadTOMLMap(invPath)
	if err != nil {
		return nil, nil, err
	}
	specs, err := ParseInventorySources(inv)
	if err != nil {
		return nil, nil, err
	}
	sources, warnings := ResolveMountedSources(repoRoot, specs)
	return sources, warnings, nil
}

func loadUpstreamLockedPatterns(upstreamRoot string) []string {
	invPath := filepath.Join(upstreamRoot, "inventory.toml")
	if _, err := os.Stat(invPath); err != nil {
		return nil
	}
	inv, err := LoadTOMLMap(invPath)
	if err != nil {
		return nil
	}
	var out []string
	out = mergeUnique(out, asStringSlice(inv, "locked"))
	if def, ok := inv["defaults"].(map[string]any); ok {
		out = mergeUnique(out, asStringSlice(def, "locked"))
	}
	if cat, ok := inv["catalog"].(map[string]any); ok {
		out = mergeUnique(out, asStringSlice(cat, "locked"))
	}
	return out
}

func localGitShortHead(dir string) string {
	if _, err := os.Stat(filepath.Join(dir, ".git")); err != nil {
		return ""
	}
	out, err := exec.Command("git", "-C", dir, "rev-parse", "--short", "HEAD").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// --- Lock Pattern Matching ----------------------------------------------------------------------

// CanonicalLockCategory normalizes category aliases to canonical lock prefixes.
func CanonicalLockCategory(cat string) string {
	switch strings.ToLower(strings.TrimSpace(cat)) {
	case "skill", "skills":
		return "skill"
	case "agent", "agents":
		return "agent"
	case "extra", "extras":
		return "extra"
	case "mcp":
		return "mcp"
	case "hook", "hooks":
		return "hook"
	case "plugin", "plugins":
		return "plugin"
	case "fragment", "fragments", "prompt", "prompts":
		return "fragment"
	case "profile", "profiles":
		return "profile"
	case "launcher", "launchers":
		return "launcher"
	default:
		return strings.ToLower(strings.TrimSpace(cat))
	}
}

// ParseRemoveEntry splits a target `remove` token (like "hook:org-security-lint", "skill:foo", or "safety/rule")
// into its canonical lock category and item name.
func ParseRemoveEntry(rem string) (category, itemID string) {
	rem = strings.TrimSpace(rem)
	if idx := strings.IndexByte(rem, ':'); idx > 0 {
		prefix := rem[:idx]
		rest := rem[idx+1:]
		switch prefix {
		case "skill", "local", "vendor":
			return "skill", NormalizeSkillName(rem)
		case "mcp", "hook", "agent", "extra", "plugin", "launcher", "profile", "fragment", "prompt":
			return CanonicalLockCategory(prefix), rest
		}
	}
	return "fragment", rem
}

// MatchLockedPattern reports whether (category, itemID) matches any pattern in patterns
// (e.g. "hook:org-security-*", "fragment:safety/*", "skill:corp-*").
func MatchLockedPattern(patterns []string, category, itemID string) bool {
	if len(patterns) == 0 || strings.TrimSpace(itemID) == "" {
		return false
	}
	wantCat := CanonicalLockCategory(category)
	checkID := itemID
	if wantCat == "skill" {
		checkID = NormalizeSkillName(itemID)
	}
	for _, raw := range patterns {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		pCat, pat, hasColon := strings.Cut(raw, ":")
		if !hasColon {
			// Bare pattern matches fragment IDs (same convention as inventory add/remove)
			if wantCat == "fragment" && MatchGlob(raw, checkID) {
				return true
			}
			continue
		}
		if CanonicalLockCategory(pCat) != wantCat {
			continue
		}
		if MatchGlob(pat, checkID) {
			return true
		}
	}
	return false
}

// MatchGlob matches value against pattern supporting `*`, `?`, and `**` (including nested `/` paths).
func MatchGlob(pattern, value string) bool {
	pattern = filepath.ToSlash(strings.TrimSpace(pattern))
	value = filepath.ToSlash(strings.TrimSpace(value))
	if pattern == "" {
		return false
	}
	if pattern == value || pattern == "*" || pattern == "**" {
		return true
	}
	// Prefix wildcard ending in "/*" or "/**" matches nested paths too (e.g. "safety/*" -> "safety/sub/rule")
	if strings.HasSuffix(pattern, "/**") {
		pref := strings.TrimSuffix(pattern, "**")
		if strings.HasPrefix(value, pref) {
			return true
		}
	}
	if strings.HasSuffix(pattern, "/*") && strings.Count(pattern, "*") == 1 {
		pref := strings.TrimSuffix(pattern, "*")
		if strings.HasPrefix(value, pref) {
			return true
		}
	}
	if ok, err := filepath.Match(pattern, value); err == nil && ok {
		return true
	}
	return globMatchSegments(strings.Split(pattern, "/"), strings.Split(value, "/"))
}

func globMatchSegments(patSegs, valSegs []string) bool {
	if len(patSegs) == 0 {
		return len(valSegs) == 0
	}
	if patSegs[0] == "**" {
		if globMatchSegments(patSegs[1:], valSegs) {
			return true
		}
		if len(valSegs) > 0 {
			return globMatchSegments(patSegs, valSegs[1:])
		}
		return false
	}
	if len(valSegs) == 0 {
		return false
	}
	ok, err := filepath.Match(patSegs[0], valSegs[0])
	if err != nil || !ok {
		return false
	}
	return globMatchSegments(patSegs[1:], valSegs[1:])
}

// IsItemLocked reports whether (category, itemID) is locked by any mounted upstream source
// (either via item metadata or source locked patterns) and returns the locking source name.
func (r *Repo) IsItemLocked(category, itemID string) (bool, string) {
	cat := CanonicalLockCategory(category)
	switch cat {
	case "fragment":
		if f := r.Fragments[itemID]; f != nil && f.Locked {
			return true, f.Source
		}
	case "profile":
		if p := r.Profiles[itemID]; p != nil && p.Locked {
			return true, p.Source
		}
	case "launcher":
		if l := r.Launchers[itemID]; l != nil && l.Locked {
			return true, l.Source
		}
	case "mcp":
		if m := r.MCP[itemID]; m != nil && m.Locked {
			return true, m.Source
		}
	case "hook":
		if h := r.Hooks[itemID]; h != nil && h.Locked {
			return true, h.Source
		}
	}
	for _, src := range r.Sources {
		if MatchLockedPattern(src.Locked, cat, itemID) {
			return true, src.Spec.Name
		}
	}
	return false, ""
}

// CheckLockedSkillshareViolations inspects local catalog/skillshare/ items against locked items
// in mounted upstream sources and returns errors for any attempted local override.
func CheckLockedSkillshareViolations(repo *Repo) []string {
	if repo == nil || len(repo.Sources) == 0 {
		return nil
	}
	// Collect locked items per category from upstream sources
	lockedItems := map[string]map[string]string{
		"skill":  {},
		"agent":  {},
		"extra":  {},
		"mcp":    {},
		"hook":   {},
		"plugin": {},
	}
	for _, src := range repo.Sources {
		if !src.Available {
			continue
		}
		items := scanSkillshareCatalogNames(src.LocalPath)
		for cat, entries := range items {
			for name, itemLocked := range entries {
				if itemLocked || MatchLockedPattern(src.Locked, cat, name) {
					if _, exists := lockedItems[cat][name]; !exists {
						lockedItems[cat][name] = src.Spec.Name
					}
				}
			}
		}
	}

	localItems := scanSkillshareCatalogNames(repo.Root)
	var errs []string
	for cat, entries := range localItems {
		for name := range entries {
			if srcName, isLocked := lockedItems[cat][name]; isLocked {
				errs = append(errs, fmt.Sprintf("catalog/skillshare: local %s:%s cannot override locked item from source %q", cat, name, srcName))
			} else {
				// Also catch pattern locks if an upstream source didn't have it or pattern applies across source
				for _, src := range repo.Sources {
					if src.Available {
						if _, existsUpstream := scanSkillshareCatalogNames(src.LocalPath)[cat][name]; existsUpstream && MatchLockedPattern(src.Locked, cat, name) {
							errs = append(errs, fmt.Sprintf("catalog/skillshare: local %s:%s cannot override locked item from source %q", cat, name, src.Spec.Name))
							break
						}
					}
				}
			}
		}
	}
	return errs
}

// scanSkillshareCatalogNames reads item names and per-item locked flags from <root>/catalog/skillshare.
func scanSkillshareCatalogNames(root string) map[string]map[string]bool {
	out := map[string]map[string]bool{
		"skill":  {},
		"agent":  {},
		"extra":  {},
		"mcp":    {},
		"hook":   {},
		"plugin": {},
	}
	catDir := filepath.Join(root, "catalog", "skillshare")
	if _, err := os.Stat(catDir); err != nil {
		legacy := filepath.Join(root, "skillshare")
		if _, lerr := os.Stat(filepath.Join(legacy, "skills")); lerr == nil {
			catDir = legacy
		} else {
			return out
		}
	}

	// Skills
	skillsRoot := filepath.Join(catDir, "skills")
	if _, err := os.Stat(skillsRoot); err == nil {
		_ = filepath.WalkDir(skillsRoot, func(p string, d fs.DirEntry, err error) error {
			if err != nil || p == skillsRoot {
				return nil
			}
			if d.IsDir() {
				if d.Name() == ".git" || d.Name() == "__pycache__" || d.Name() == "node_modules" || strings.HasPrefix(d.Name(), ".") {
					return filepath.SkipDir
				}
				skillMD := filepath.Join(p, "SKILL.md")
				if st, err := os.Stat(skillMD); err == nil && !st.IsDir() {
					locked := skillHasLockedMeta(p, skillMD)
					out["skill"][filepath.Base(p)] = locked
					return filepath.SkipDir
				}
			}
			return nil
		})
	}

	// Agents
	if entries, err := os.ReadDir(filepath.Join(catDir, "agents")); err == nil {
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".") {
				continue
			}
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".md") {
				out["agent"][strings.TrimSuffix(e.Name(), ".md")] = mdHasLockedFrontmatter(filepath.Join(catDir, "agents", e.Name()))
			} else if e.IsDir() {
				out["agent"][e.Name()] = false
			}
		}
	}

	// Extras dirs
	if entries, err := os.ReadDir(filepath.Join(catDir, "extras")); err == nil {
		for _, e := range entries {
			if e.IsDir() && !strings.HasPrefix(e.Name(), ".") {
				out["extra"][e.Name()] = false
			}
		}
	}

	// config.yaml (MCP, Hooks, Extras, Plugins)
	if rawCfg, err := os.ReadFile(filepath.Join(catDir, "config.yaml")); err == nil {
		var doc map[string]any
		if yaml.Unmarshal(rawCfg, &doc) == nil && doc != nil {
			if mcpSec, ok := doc["mcp"].(map[string]any); ok {
				if srvs, ok := mcpSec["servers"].(map[string]any); ok {
					for name, rv := range srvs {
						sm, _ := rv.(map[string]any)
						out["mcp"][name] = yamlBool(sm, "locked")
					}
				}
			}
			if hooksSec, ok := doc["hooks"].(map[string]any); ok {
				if ents, ok := hooksSec["entries"].(map[string]any); ok {
					for name, rv := range ents {
						hm, _ := rv.(map[string]any)
						out["hook"][name] = yamlBool(hm, "locked")
					}
				}
			}
			if exList, ok := doc["extras"].([]any); ok {
				for _, rv := range exList {
					if em, ok := rv.(map[string]any); ok {
						name := strings.TrimSpace(fmt.Sprint(em["name"]))
						if name != "" && name != "<nil>" {
							out["extra"][name] = yamlBool(em, "locked")
						}
					}
				}
			}
			if plMap, ok := doc["plugins"].(map[string]any); ok {
				pkgs := plMap
				isV2 := false
				if sub, ok := plMap["packages"].(map[string]any); ok {
					pkgs = sub
					isV2 = true
				}
				for name, rv := range pkgs {
					if !isV2 && (name == "version" || name == "packages") {
						continue
					}
					pm, _ := rv.(map[string]any)
					out["plugin"][name] = yamlBool(pm, "locked")
				}
			} else if plList, ok := doc["plugins"].([]any); ok {
				for _, rv := range plList {
					if pm, ok := rv.(map[string]any); ok {
						name := strings.TrimSpace(fmt.Sprint(pm["name"]))
						if name != "" && name != "<nil>" {
							out["plugin"][name] = yamlBool(pm, "locked")
						}
					}
				}
			}
		}
	}
	return out
}

func yamlBool(m map[string]any, key string) bool {
	if m == nil {
		return false
	}
	b, _ := m[key].(bool)
	return b
}

func skillHasLockedMeta(skillDir, skillMD string) bool {
	if mdHasLockedFrontmatter(skillMD) {
		return true
	}
	stPath := filepath.Join(skillDir, "skill.toml")
	if _, err := os.Stat(stPath); err == nil {
		if m, err := LoadTOMLMap(stPath); err == nil {
			if asBool(m, "locked", false) {
				return true
			}
		}
	}
	return false
}

func mdHasLockedFrontmatter(mdPath string) bool {
	b, err := os.ReadFile(mdPath)
	if err != nil {
		return false
	}
	text := string(b)
	if !strings.HasPrefix(text, "---\n") && !strings.HasPrefix(text, "---\r\n") {
		return false
	}
	rest := text[4:]
	end := strings.Index(rest, "\n---")
	if end == -1 {
		return false
	}
	var fm map[string]any
	if yaml.Unmarshal([]byte(rest[:end]), &fm) == nil && fm != nil {
		return yamlBool(fm, "locked")
	}
	return false
}
