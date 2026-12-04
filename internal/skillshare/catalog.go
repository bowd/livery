package skillshare

import (
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"github.com/bowd/livery/internal/model"
	"gopkg.in/yaml.v3"
)

// CatalogDir returns the standalone library-only skillshare git repo directory:
// <dataHome>/catalog/skillshare (falls back to legacy <dataHome>/skillshare if only that exists).
func CatalogDir(dataHome string) string {
	modern := filepath.Join(dataHome, "catalog", "skillshare")
	if _, err := os.Stat(modern); err == nil {
		return modern
	}
	legacy := filepath.Join(dataHome, "skillshare")
	if _, err := os.Stat(filepath.Join(legacy, "skills")); err == nil {
		return legacy
	}
	return modern
}

func CatalogSkillsDir(dataHome string) string {
	return filepath.Join(CatalogDir(dataHome), "skills")
}

func CatalogAgentsDir(dataHome string) string {
	return filepath.Join(CatalogDir(dataHome), "agents")
}

func CatalogExtrasDir(dataHome string) string {
	return filepath.Join(CatalogDir(dataHome), "extras")
}

func CatalogConfigPath(dataHome string) string {
	return filepath.Join(CatalogDir(dataHome), "config.yaml")
}

// NormalizeCatalogLibraryConfig ensures library-only invariants in catalog/skillshare/config.yaml
// (`targets: []` on MCP servers without explicit targets so Skillshare preflight never errors when
// top-level `targets: {}` is empty, and `bindings: {}` on plugins).
func NormalizeCatalogLibraryConfig(dataHome string) {
	cfgPath := CatalogConfigPath(dataHome)
	b, err := os.ReadFile(cfgPath)
	if err != nil {
		return
	}
	var doc map[string]any
	if err := yaml.Unmarshal(b, &doc); err != nil || doc == nil {
		return
	}
	changed := false
	if mcpSec, ok := doc["mcp"].(map[string]any); ok {
		if srvs, ok := mcpSec["servers"].(map[string]any); ok {
			for _, rv := range srvs {
				if sm, ok := rv.(map[string]any); ok {
					if _, has := sm["targets"]; !has {
						sm["targets"] = []any{}
						changed = true
					}
				}
			}
		}
	}
	if plSec, ok := doc["plugins"].(map[string]any); ok {
		if pkgs, ok := plSec["packages"].(map[string]any); ok {
			for _, rv := range pkgs {
				if pm, ok := rv.(map[string]any); ok {
					if bmap, ok := pm["bindings"].(map[string]any); ok && len(bmap) > 0 {
						pm["bindings"] = map[string]any{}
						changed = true
					}
				}
			}
		}
	}
	if changed {
		if out, err := encodeYAML(doc); err == nil {
			_ = os.WriteFile(cfgPath, out, 0o644)
		}
	}
}

// EnvOverridePath returns the per-environment local-only Skillshare override file:
// <dataHome>/env-overrides/<envID>.yaml.
func EnvOverridePath(dataHome, envID string) string {
	return filepath.Join(dataHome, "env-overrides", envID+".yaml")
}

type CatalogItem struct {
	Name        string         `json:"name"`
	Category    string         `json:"category"` // skills | agents | extras | mcp | hooks | plugins
	RelPath     string         `json:"rel_path,omitempty"`
	Dir         string         `json:"-"`
	Description string         `json:"description,omitempty"`
	Summary     string         `json:"summary,omitempty"`
	Words       int            `json:"words,omitempty"`
	Source      string         `json:"source,omitempty"`
	Locked      bool           `json:"locked,omitempty"`
	Raw         map[string]any `json:"-"`
}

type CatalogContents struct {
	Dir             string         `json:"dir"`
	Config          string         `json:"config"`
	Skills          []RepoSkill    `json:"skills"`
	Agents          []CatalogItem  `json:"agents"`
	Extras          []CatalogItem  `json:"extras"`
	MCP             []CatalogItem  `json:"mcp"`
	Hooks           []CatalogItem  `json:"hooks"`
	Plugins         []CatalogItem  `json:"plugins"`
	LockedConflicts []string       `json:"locked_conflicts,omitempty"`
	RawConfig       map[string]any `json:"-"`
}

// EnsureCatalogInitialized ensures <dataHome>/catalog/skillshare exists as a clean standalone git repo
// with library-only config.yaml (targets: {}) so stock `skillshare ui` Git Sync never leaks parent files.
func EnsureCatalogInitialized(dataHome string) error {
	dir := filepath.Join(dataHome, "catalog", "skillshare")
	for _, sub := range []string{"skills", "agents", "extras"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			return err
		}
	}
	cfgPath := filepath.Join(dir, "config.yaml")
	if _, err := os.Stat(cfgPath); os.IsNotExist(err) {
		doc := map[string]any{
			"mode":          "merge",
			"git_root":      "root",
			"sources":       map[string]any{"skills": filepath.Join(dir, "skills")},
			"extras_source": filepath.Join(dir, "extras"),
			"targets":       map[string]any{},
			"hooks": map[string]any{
				"entries": map[string]any{
					BuiltinIdentityHookName: BuiltinIdentityHookSpec(),
				},
			},
		}
		b, err := encodeYAML(doc)
		if err != nil {
			return err
		}
		if err := os.WriteFile(cfgPath, b, 0o644); err != nil {
			return err
		}
	} else if raw, err := os.ReadFile(cfgPath); err == nil {
		// Ensure git_root: root matches our root-level .git and relative source paths resolve cleanly.
		var doc map[string]any
		if yaml.Unmarshal(raw, &doc) == nil && doc != nil {
			changed := false
			if gr, _ := doc["git_root"].(string); gr == "" {
				doc["git_root"] = "root"
				changed = true
			}
			if src, ok := doc["sources"].(map[string]any); ok {
				if sk, ok := src["skills"].(string); ok && sk != "" && !filepath.IsAbs(sk) && !strings.HasPrefix(sk, "~") {
					src["skills"] = filepath.Join(dir, sk)
					changed = true
				}
			}
			if ex, ok := doc["extras_source"].(string); ok && ex != "" && !filepath.IsAbs(ex) && !strings.HasPrefix(ex, "~") {
				doc["extras_source"] = filepath.Join(dir, ex)
				changed = true
			}
			if changed {
				if b, err := encodeYAML(doc); err == nil {
					_ = os.WriteFile(cfgPath, b, 0o644)
				}
			}
		}
	}
	// Ensure standalone .git so stock `skillshare` Git Sync ONLY sees catalog/skillshare!
	if _, err := os.Stat(filepath.Join(dir, ".git")); os.IsNotExist(err) {
		if err := runGit(dir, "init", "-q"); err == nil {
			_ = runGit(dir, "config", "user.name", "livery")
			_ = runGit(dir, "config", "user.email", "livery@local")
			_ = os.WriteFile(filepath.Join(dir, ".gitignore"), []byte(".DS_Store\n__pycache__/\n"), 0o644)
			_ = runGit(dir, "add", "-A")
			_ = runGit(dir, "commit", "-q", "-m", "Initialize livery skillshare catalog")
		}
	}
	return nil
}

func runGit(dir string, args ...string) error {
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	return cmd.Run()
}

func extractFrontmatterBool(md, field string) bool {
	if !strings.HasPrefix(md, "---\n") && !strings.HasPrefix(md, "---\r\n") {
		return false
	}
	rest := md[4:]
	end := strings.Index(rest, "\n---")
	if end == -1 {
		return false
	}
	var fm map[string]any
	if yaml.Unmarshal([]byte(rest[:end]), &fm) == nil && fm != nil {
		b, _ := fm[field].(bool)
		return b
	}
	return false
}

func skillDirLocked(dir, md string) bool {
	if extractFrontmatterBool(md, "locked") {
		return true
	}
	if m, err := model.LoadTOMLMap(filepath.Join(dir, "skill.toml")); err == nil {
		if b, ok := m["locked"].(bool); ok && b {
			return true
		}
	}
	return false
}

func mapBoolField(m map[string]any, key string) bool {
	if m == nil {
		return false
	}
	b, _ := m[key].(bool)
	return b
}

// LoadCatalog discovers all 6 stock skillshare library item categories from <dataHome>/catalog/skillshare/,
// merging any read-only upstream [sources.*] declared in <dataHome>/inventory.toml.
func LoadCatalog(dataHome string) *CatalogContents {
	sources, _, err := model.LoadMountedSources(dataHome)
	if err == nil && len(sources) > 0 {
		return LoadCatalogWithSources(dataHome, sources)
	}
	return ensureBuiltinCatalogItems(LoadCatalogLocal(dataHome))
}

// LoadCatalogForRepo loads the merged local + upstream skillshare catalog for an already-loaded Repo.
func LoadCatalogForRepo(repo *model.Repo) *CatalogContents {
	if repo == nil {
		return &CatalogContents{}
	}
	if len(repo.Sources) == 0 {
		return ensureBuiltinCatalogItems(LoadCatalogLocal(repo.Root))
	}
	return LoadCatalogWithSources(repo.Root, repo.Sources)
}

// LoadCatalogWithSources merges upstream mounted sources (lower precedence unless locked)
// with the active repo's local catalog (higher precedence unless upstream item is locked).
func LoadCatalogWithSources(dataHome string, sources []*model.MountedSource) *CatalogContents {
	localCat := LoadCatalogLocal(dataHome)
	if len(sources) == 0 {
		return ensureBuiltinCatalogItems(localCat)
	}

	out := &CatalogContents{
		Dir:       localCat.Dir,
		Config:    localCat.Config,
		Skills:    []RepoSkill{},
		Agents:    []CatalogItem{},
		Extras:    []CatalogItem{},
		MCP:       []CatalogItem{},
		Hooks:     []CatalogItem{},
		Plugins:   []CatalogItem{},
		RawConfig: localCat.RawConfig,
	}

	skillsByName := map[string]RepoSkill{}
	agentsByName := map[string]CatalogItem{}
	extrasByName := map[string]CatalogItem{}
	mcpByName := map[string]CatalogItem{}
	hooksByName := map[string]CatalogItem{}
	pluginsByName := map[string]CatalogItem{}

	mergeItem := func(dst map[string]CatalogItem, it CatalogItem, sourceName string, lockedPatterns []string, lockCat string) {
		it.Source = sourceName
		if sourceName != "" {
			it.Locked = it.Locked || model.MatchLockedPattern(lockedPatterns, lockCat, it.Name)
		} else {
			it.Locked = false
		}
		if cur, exists := dst[it.Name]; exists && cur.Locked {
			if sourceName == "" {
				out.LockedConflicts = append(out.LockedConflicts, fmt.Sprintf("catalog/skillshare: local %s:%s cannot override locked item from source %q", lockCat, it.Name, cur.Source))
			}
			return
		}
		dst[it.Name] = it
	}

	// 1. Upstream sources first (sorted order from repo.Sources)
	for _, src := range sources {
		if src == nil || !src.Available {
			continue
		}
		upCat := LoadCatalogLocal(src.LocalPath)
		for _, rs := range upCat.Skills {
			rs.Source = src.Spec.Name
			rs.Locked = rs.Locked || model.MatchLockedPattern(src.Locked, "skill", rs.Name)
			if cur, exists := skillsByName[rs.Name]; exists && cur.Locked {
				continue
			}
			skillsByName[rs.Name] = rs
		}
		for _, it := range upCat.Agents {
			mergeItem(agentsByName, it, src.Spec.Name, src.Locked, "agent")
		}
		for _, it := range upCat.Extras {
			mergeItem(extrasByName, it, src.Spec.Name, src.Locked, "extra")
		}
		for _, it := range upCat.MCP {
			mergeItem(mcpByName, it, src.Spec.Name, src.Locked, "mcp")
		}
		for _, it := range upCat.Hooks {
			mergeItem(hooksByName, it, src.Spec.Name, src.Locked, "hook")
		}
		for _, it := range upCat.Plugins {
			mergeItem(pluginsByName, it, src.Spec.Name, src.Locked, "plugin")
		}
	}

	// 2. Local repo overrides unlocked upstream items; locked upstream items win and record conflict
	for _, rs := range localCat.Skills {
		rs.Source = ""
		rs.Locked = false
		if cur, exists := skillsByName[rs.Name]; exists && cur.Locked {
			out.LockedConflicts = append(out.LockedConflicts, fmt.Sprintf("catalog/skillshare: local skill:%s cannot override locked item from source %q", rs.Name, cur.Source))
			continue
		}
		skillsByName[rs.Name] = rs
	}
	for _, it := range localCat.Agents {
		mergeItem(agentsByName, it, "", nil, "agent")
	}
	for _, it := range localCat.Extras {
		mergeItem(extrasByName, it, "", nil, "extra")
	}
	for _, it := range localCat.MCP {
		mergeItem(mcpByName, it, "", nil, "mcp")
	}
	for _, it := range localCat.Hooks {
		mergeItem(hooksByName, it, "", nil, "hook")
	}
	for _, it := range localCat.Plugins {
		mergeItem(pluginsByName, it, "", nil, "plugin")
	}

	for _, rs := range skillsByName {
		out.Skills = append(out.Skills, rs)
	}
	sort.Slice(out.Skills, func(i, j int) bool { return out.Skills[i].Name < out.Skills[j].Name })

	collectSorted := func(m map[string]CatalogItem) []CatalogItem {
		res := make([]CatalogItem, 0, len(m))
		for _, it := range m {
			res = append(res, it)
		}
		sort.Slice(res, func(i, j int) bool { return res[i].Name < res[j].Name })
		return res
	}
	out.Agents = collectSorted(agentsByName)
	out.Extras = collectSorted(extrasByName)
	out.MCP = collectSorted(mcpByName)
	out.Hooks = collectSorted(hooksByName)
	out.Plugins = collectSorted(pluginsByName)
	sort.Strings(out.LockedConflicts)
	return ensureBuiltinCatalogItems(out)
}

// LoadCatalogLocal discovers all 6 stock skillshare library item categories from a single <dataHome>/catalog/skillshare/
// without mounting upstream [sources.*].
func LoadCatalogLocal(dataHome string) *CatalogContents {
	dir := CatalogDir(dataHome)
	cfgPath := filepath.Join(dir, "config.yaml")
	cat := &CatalogContents{
		Dir:       dir,
		Config:    cfgPath,
		Skills:    []RepoSkill{},
		Agents:    []CatalogItem{},
		Extras:    []CatalogItem{},
		MCP:       []CatalogItem{},
		Hooks:     []CatalogItem{},
		Plugins:   []CatalogItem{},
		RawConfig: map[string]any{},
	}

	// 1. Skills (skills/<name>/SKILL.md)
	skillsRoot := filepath.Join(dir, "skills")
	if _, err := os.Stat(skillsRoot); err == nil {
		_ = filepath.WalkDir(skillsRoot, func(p string, d fs.DirEntry, err error) error {
			if err != nil || p == skillsRoot {
				return nil
			}
			if d.IsDir() {
				name := d.Name()
				if name == ".git" || name == "__pycache__" || name == "node_modules" || strings.HasPrefix(name, ".") {
					return filepath.SkipDir
				}
				skillMD := filepath.Join(p, "SKILL.md")
				if st, err := os.Stat(skillMD); err == nil && !st.IsDir() {
					raw, _ := os.ReadFile(skillMD)
					rel, _ := filepath.Rel(skillsRoot, p)
					cat.Skills = append(cat.Skills, RepoSkill{
						Name:        filepath.Base(p),
						RelPath:     filepath.ToSlash(rel),
						Dir:         p,
						Description: extractFrontmatterField(string(raw), "description"),
						Bytes:       len(raw),
						Words:       len(strings.Fields(string(raw))),
						Locked:      skillDirLocked(p, string(raw)),
					})
					return filepath.SkipDir
				}
			}
			return nil
		})
	}
	sort.Slice(cat.Skills, func(i, j int) bool { return cat.Skills[i].Name < cat.Skills[j].Name })

	// 2. Agents (agents/*.md or agents/<name>/)
	agentsRoot := filepath.Join(dir, "agents")
	if entries, err := os.ReadDir(agentsRoot); err == nil {
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".") {
				continue
			}
			if !e.IsDir() && strings.HasSuffix(e.Name(), ".md") {
				raw, _ := os.ReadFile(filepath.Join(agentsRoot, e.Name()))
				name := strings.TrimSuffix(e.Name(), ".md")
				cat.Agents = append(cat.Agents, CatalogItem{
					Name:        name,
					Category:    "agents",
					RelPath:     e.Name(),
					Dir:         filepath.Join(agentsRoot, e.Name()),
					Description: extractFrontmatterField(string(raw), "description"),
					Words:       len(strings.Fields(string(raw))),
					Locked:      extractFrontmatterBool(string(raw), "locked"),
				})
			} else if e.IsDir() {
				cat.Agents = append(cat.Agents, CatalogItem{
					Name:     e.Name(),
					Category: "agents",
					RelPath:  e.Name(),
					Dir:      filepath.Join(agentsRoot, e.Name()),
				})
			}
		}
	}
	sort.Slice(cat.Agents, func(i, j int) bool { return cat.Agents[i].Name < cat.Agents[j].Name })

	// Parse catalog config.yaml for MCP, Hooks, Extras, Plugins
	if rawCfg, err := os.ReadFile(cfgPath); err == nil {
		var doc map[string]any
		if yaml.Unmarshal(rawCfg, &doc) == nil && doc != nil {
			cat.RawConfig = doc
		}
	}

	// 3. MCP servers (mcp.servers)
	if mcpSec, ok := cat.RawConfig["mcp"].(map[string]any); ok {
		if srvs, ok := mcpSec["servers"].(map[string]any); ok {
			var names []string
			for k := range srvs {
				names = append(names, k)
			}
			sort.Strings(names)
			for _, name := range names {
				sm, _ := srvs[name].(map[string]any)
				summary := ""
				if sm != nil {
					if u, ok := sm["url"].(string); ok && u != "" {
						summary = u
					} else if c, ok := sm["command"].(string); ok && c != "" {
						summary = c
					}
				}
				cat.MCP = append(cat.MCP, CatalogItem{
					Name:     name,
					Category: "mcp",
					Summary:  summary,
					Locked:   mapBoolField(sm, "locked"),
					Raw:      sm,
				})
			}
		}
	}

	// 4. Hooks (hooks.entries)
	if hooksSec, ok := cat.RawConfig["hooks"].(map[string]any); ok {
		if ents, ok := hooksSec["entries"].(map[string]any); ok {
			var names []string
			for k := range ents {
				names = append(names, k)
			}
			sort.Strings(names)
			for _, name := range names {
				hm, _ := ents[name].(map[string]any)
				desc := ""
				if hm != nil {
					desc, _ = hm["description"].(string)
				}
				cat.Hooks = append(cat.Hooks, CatalogItem{
					Name:        name,
					Category:    "hooks",
					Description: desc,
					Locked:      mapBoolField(hm, "locked"),
					Raw:         hm,
				})
			}
		}
	}

	// 5. Extras (extras list in config.yaml, plus dirs under extras/)
	seenExtras := map[string]bool{}
	if exList, ok := cat.RawConfig["extras"].([]any); ok {
		for _, raw := range exList {
			em, _ := raw.(map[string]any)
			if em == nil {
				continue
			}
			name := strings.TrimSpace(fmt.Sprint(em["name"]))
			if name == "" || name == "<nil>" || seenExtras[name] {
				continue
			}
			seenExtras[name] = true
			cat.Extras = append(cat.Extras, CatalogItem{
				Name:     name,
				Category: "extras",
				Summary:  fmt.Sprint(em["mode"]),
				Locked:   mapBoolField(em, "locked"),
				Raw:      em,
			})
		}
	}
	if entries, err := os.ReadDir(filepath.Join(dir, "extras")); err == nil {
		for _, e := range entries {
			if e.IsDir() && !strings.HasPrefix(e.Name(), ".") && !seenExtras[e.Name()] {
				seenExtras[e.Name()] = true
				cat.Extras = append(cat.Extras, CatalogItem{
					Name:     e.Name(),
					Category: "extras",
					Dir:      filepath.Join(dir, "extras", e.Name()),
				})
			}
		}
	}
	sort.Slice(cat.Extras, func(i, j int) bool { return cat.Extras[i].Name < cat.Extras[j].Name })

	// 6. Plugins (skillshare v2 schema: plugins.version + plugins.packages.<name>, plus legacy flat/list fallback)
	if plMap, ok := cat.RawConfig["plugins"].(map[string]any); ok {
		pkgs := plMap
		isV2 := false
		if sub, ok := plMap["packages"].(map[string]any); ok {
			pkgs = sub
			isV2 = true
		}
		var names []string
		for k := range pkgs {
			if !isV2 && (k == "version" || k == "packages") {
				continue
			}
			names = append(names, k)
		}
		sort.Strings(names)
		for _, name := range names {
			pm, _ := pkgs[name].(map[string]any)
			cat.Plugins = append(cat.Plugins, CatalogItem{
				Name:     name,
				Category: "plugins",
				Summary:  summarizePluginSpec(pm),
				Locked:   mapBoolField(pm, "locked"),
				Raw:      pm,
			})
		}
	} else if plList, ok := cat.RawConfig["plugins"].([]any); ok {
		for _, raw := range plList {
			pm, _ := raw.(map[string]any)
			if pm == nil {
				continue
			}
			name := strings.TrimSpace(fmt.Sprint(pm["name"]))
			if name == "" || name == "<nil>" {
				continue
			}
			cat.Plugins = append(cat.Plugins, CatalogItem{
				Name:     name,
				Category: "plugins",
				Summary:  summarizePluginSpec(pm),
				Locked:   mapBoolField(pm, "locked"),
				Raw:      pm,
			})
		}
		sort.Slice(cat.Plugins, func(i, j int) bool { return cat.Plugins[i].Name < cat.Plugins[j].Name })
	}

	return cat
}

func summarizePluginSpec(pm map[string]any) string {
	if pm == nil {
		return ""
	}
	var bits []string
	if src, _ := pm["source"].(string); src != "" {
		s := strings.TrimPrefix(src, "https://github.com/")
		s = strings.TrimSuffix(s, ".git")
		bits = append(bits, s)
	}
	if bmap, ok := pm["bindings"].(map[string]any); ok && len(bmap) > 0 {
		var tgts []string
		for k := range bmap {
			tgts = append(tgts, k)
		}
		sort.Strings(tgts)
		bits = append(bits, strings.Join(tgts, ", "))
	}
	return strings.Join(bits, " · ")
}

// ItemNamesByCategory returns category -> sorted catalog item names for Matrix building.
func (c *CatalogContents) ItemNamesByCategory() map[string][]string {
	out := map[string][]string{
		"skills":  {},
		"agents":  {},
		"extras":  {},
		"mcp":     {},
		"hooks":   {},
		"plugins": {},
	}
	for _, s := range c.Skills {
		out["skills"] = append(out["skills"], s.Name)
	}
	for _, a := range c.Agents {
		out["agents"] = append(out["agents"], a.Name)
	}
	for _, e := range c.Extras {
		out["extras"] = append(out["extras"], e.Name)
	}
	for _, m := range c.MCP {
		out["mcp"] = append(out["mcp"], m.Name)
	}
	for _, h := range c.Hooks {
		out["hooks"] = append(out["hooks"], h.Name)
	}
	for _, p := range c.Plugins {
		out["plugins"] = append(out["plugins"], p.Name)
	}
	return out
}

// --- Per-Environment Local-Only Skillshare Overrides --------------------------------------------

// EnvLocalOverride stores host-specific Skillshare settings & local-only items that live outside
// the shared Catalog/Matrix distribution and must be preserved across outward syncs.
type EnvLocalOverride struct {
	Mode         string         `yaml:"mode,omitempty" json:"mode,omitempty"`
	Targets      map[string]any `yaml:"targets,omitempty" json:"targets,omitempty"`
	Projects     map[string]any `yaml:"projects,omitempty" json:"projects,omitempty"`
	LocalSkills  []string       `yaml:"local_skills,omitempty" json:"local_skills,omitempty"`
	LocalMCP     map[string]any `yaml:"local_mcp,omitempty" json:"local_mcp,omitempty"`
	LocalHooks   map[string]any `yaml:"local_hooks,omitempty" json:"local_hooks,omitempty"`
	LocalPlugins map[string]any `yaml:"local_plugins,omitempty" json:"local_plugins,omitempty"`
	LocalExtras  []any          `yaml:"local_extras,omitempty" json:"local_extras,omitempty"`
	ExtraConfig  map[string]any `yaml:"extra_config,omitempty" json:"extra_config,omitempty"`
}

func LoadEnvOverride(dataHome string, t *model.Target) *EnvLocalOverride {
	ov := &EnvLocalOverride{
		Mode:         t.SkillshareMode,
		Targets:      map[string]any{},
		Projects:     map[string]any{},
		LocalSkills:  []string{},
		LocalMCP:     map[string]any{},
		LocalHooks:   map[string]any{},
		LocalPlugins: map[string]any{},
		LocalExtras:  []any{},
		ExtraConfig:  map[string]any{},
	}
	if ov.Mode == "" {
		ov.Mode = "merge"
	}
	p := EnvOverridePath(dataHome, t.ID)
	if b, err := os.ReadFile(p); err == nil {
		_ = yaml.Unmarshal(b, ov)
		if ov.Mode == "" {
			ov.Mode = "merge"
		}
		if ov.Targets == nil {
			ov.Targets = map[string]any{}
		}
		if ov.Projects == nil {
			ov.Projects = map[string]any{}
		}
		if ov.LocalMCP == nil {
			ov.LocalMCP = map[string]any{}
		}
		if ov.LocalHooks == nil {
			ov.LocalHooks = map[string]any{}
		}
		if ov.LocalPlugins == nil {
			ov.LocalPlugins = map[string]any{}
		}
		if ov.ExtraConfig == nil {
			ov.ExtraConfig = map[string]any{}
		}
		return ov
	}
	// Default target map from inventory target settings
	for _, st := range t.EffectiveSkillshareTargets() {
		if st == "codex" {
			cp := t.ProviderSkillDirs["codex"]
			if cp == "" {
				cp = "~/.codex/skills"
			}
			ov.Targets[st] = map[string]any{"skills": map[string]any{"path": cp}}
		} else {
			ov.Targets[st] = map[string]any{}
		}
	}
	return ov
}

func SaveEnvOverride(dataHome, envID string, ov *EnvLocalOverride) error {
	p := EnvOverridePath(dataHome, envID)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	var buf []byte
	var err error
	buf, err = yaml.Marshal(ov)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".env-ov-*.yaml")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(buf); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	return os.Rename(tmpName, p)
}

// EnvEnabledItems holds the resolved set of Catalog items enabled for one environment (direct + Profile).
type EnvEnabledItems struct {
	Skills  []string
	Agents  []string
	Extras  []string
	MCP     []string
	Hooks   []string
	Plugins []string
}

func deepCloneAny(v any) any {
	b, err := yaml.Marshal(v)
	if err != nil {
		return v
	}
	var out any
	if yaml.Unmarshal(b, &out) != nil {
		return v
	}
	return out
}

// CompileEnvSkillshareConfig compiles an environment's stock skillshare config.yaml and selects
// only the enabled Catalog items + preserves all environment-local overrides.
func CompileEnvSkillshareConfig(dataHome string, t *model.Target, enabled EnvEnabledItems, home string) (configYAML []byte, selectedSkills []RepoSkill, selectedAgents []CatalogItem, err error) {
	cat := LoadCatalog(dataHome)
	ov := LoadEnvOverride(dataHome, t)

	sroot := strings.TrimRight(t.SkillshareRoot, "/")
	if sroot == "" {
		sroot = "~/.local/share/livery/skillshare"
	}

	// Selected skills from Catalog (always include locked upstream skills)
	wantSkills := map[string]bool{}
	for _, s := range enabled.Skills {
		wantSkills[model.NormalizeSkillName(s)] = true
	}
	for _, rs := range cat.Skills {
		if wantSkills[rs.Name] || rs.Locked {
			selectedSkills = append(selectedSkills, rs)
		}
	}

	// Selected agents from Catalog (always include locked upstream agents)
	wantAgents := map[string]bool{}
	for _, a := range enabled.Agents {
		wantAgents[a] = true
	}
	for _, ag := range cat.Agents {
		if wantAgents[ag.Name] || ag.Locked {
			selectedAgents = append(selectedAgents, ag)
		}
	}

	hasAnySkills := len(selectedSkills) > 0 || len(ov.LocalSkills) > 0

	// Build targets map from ov.Targets
	targetsDoc := map[string]any{}
	var tnames []string
	for k := range ov.Targets {
		tnames = append(tnames, k)
	}
	sort.Strings(tnames)
	if len(tnames) == 0 {
		tnames = t.EffectiveSkillshareTargets()
	}
	for _, tn := range tnames {
		rawT := ov.Targets[tn]
		tm, _ := deepCloneAny(rawT).(map[string]any)
		if tm == nil {
			tm = map[string]any{}
		}
		if !hasAnySkills {
			scfg, _ := tm["skills"].(map[string]any)
			if scfg == nil {
				scfg = map[string]any{}
				tm["skills"] = scfg
			}
			scfg["enabled"] = false
		}
		if tn == "codex" {
			scfg, _ := tm["skills"].(map[string]any)
			if scfg == nil {
				scfg = map[string]any{}
				tm["skills"] = scfg
			}
			if _, hasPath := scfg["path"]; !hasPath {
				cp := t.ProviderSkillDirs["codex"]
				if cp == "" {
					cp = "~/.codex/skills"
				}
				scfg["path"] = cp
			}
		}
		targetsDoc[tn] = tm
	}

	doc := map[string]any{
		"mode":     ov.Mode,
		"git_root": "root",
		"sources":  map[string]any{"skills": sroot + "/skills"},
		"targets":  targetsDoc,
	}
	if len(selectedAgents) > 0 {
		doc["sources"].(map[string]any)["agents"] = sroot + "/agents"
	}

	// MCP servers: Catalog enabled (+ locked upstream) + LocalMCP (never overwriting locked upstream)
	wantMCP := map[string]bool{}
	for _, m := range enabled.MCP {
		wantMCP[m] = true
	}
	lockedMCP := map[string]bool{}
	mcpServers := map[string]any{}
	for _, item := range cat.MCP {
		if (wantMCP[item.Name] || item.Locked) && item.Raw != nil {
			cloned := deepCloneAny(item.Raw)
			if home != "" {
				cloned = substHome(cloned, home)
			}
			// Strip library-only `targets: []` placeholder and livery `locked` metadata key
			if cm, ok := cloned.(map[string]any); ok {
				delete(cm, "locked")
				if tgts, has := cm["targets"]; has {
					switch tv := tgts.(type) {
					case []any:
						if len(tv) == 0 {
							delete(cm, "targets")
						}
					case []string:
						if len(tv) == 0 {
							delete(cm, "targets")
						}
					}
				}
			}
			mcpServers[item.Name] = cloned
			if item.Locked {
				lockedMCP[item.Name] = true
			}
		}
	}
	for k, v := range ov.LocalMCP {
		if lockedMCP[k] {
			continue
		}
		cloned := deepCloneAny(v)
		if home != "" {
			cloned = substHome(cloned, home)
		}
		mcpServers[k] = cloned
	}
	if len(mcpServers) > 0 {
		var mcpTargets []string
		seenMT := map[string]bool{}
		for _, tn := range tnames {
			canon := tn
			if a, ok := MCPAliases[tn]; ok {
				canon = a
			}
			if MCPTargets[canon] && !seenMT[canon] {
				seenMT[canon] = true
				mcpTargets = append(mcpTargets, canon)
			}
		}
		doc["mcp"] = map[string]any{
			"targets": mcpTargets,
			"servers": mcpServers,
		}
	}

	// Hooks: Catalog enabled (+ locked upstream) + LocalHooks (never overwriting locked upstream)
	wantHooks := map[string]bool{}
	for _, h := range enabled.Hooks {
		wantHooks[h] = true
	}
	hostHookTargets := map[string]bool{}
	for _, tn := range tnames {
		canon := tn
		if a, ok := HookAliases[tn]; ok {
			canon = a
		}
		hostHookTargets[canon] = true
		hostHookTargets[tn] = true
	}
	lockedHooks := map[string]bool{}
	hookEntries := map[string]any{}
	for _, item := range cat.Hooks {
		if (wantHooks[item.Name] || item.Locked) && item.Raw != nil {
			if item.Name == BuiltinIdentityHookName && t.ExternalHook(BuiltinIdentityHookName) {
				continue
			}
			if item.Name == BuiltinIdentityHookName && item.Source == "builtin" {
				if builtIn := buildLiveryIdentitySkillshareHook(t, tnames, home); builtIn != nil {
					hookEntries[item.Name] = builtIn
				}
				continue
			}
			cloned := deepCloneAny(item.Raw)
			if home != "" {
				cloned = substHome(cloned, home)
			}
			if hm, ok := cloned.(map[string]any); ok {
				delete(hm, "locked")
				if item.Name == BuiltinIdentityHookName {
					if bmap, ok := hm["bindings"].(map[string]any); ok {
						filtered := map[string]any{}
						for bt, bv := range bmap {
							canon := bt
							if a, ok := HookAliases[bt]; ok {
								canon = a
							}
							if hostHookTargets[bt] || hostHookTargets[canon] {
								filtered[bt] = bv
							}
						}
						if len(filtered) == 0 {
							continue
						}
						hm["bindings"] = filtered
					}
				}
			}
			hookEntries[item.Name] = cloned
			if item.Locked {
				lockedHooks[item.Name] = true
			}
		}
	}
	for k, v := range ov.LocalHooks {
		if lockedHooks[k] {
			continue
		}
		cloned := deepCloneAny(v)
		if home != "" {
			cloned = substHome(cloned, home)
		}
		hookEntries[k] = cloned
	}
	if len(hookEntries) > 0 {
		doc["hooks"] = map[string]any{"entries": hookEntries}
	}

	// Extras: Catalog enabled (+ locked upstream) + LocalExtras
	wantExtras := map[string]bool{}
	for _, e := range enabled.Extras {
		wantExtras[e] = true
	}
	var extrasOut []any
	for _, item := range cat.Extras {
		if (wantExtras[item.Name] || item.Locked) && item.Raw != nil {
			cloned := deepCloneAny(item.Raw)
			if em, ok := cloned.(map[string]any); ok {
				delete(em, "locked")
			}
			extrasOut = append(extrasOut, cloned)
		}
	}
	for _, le := range ov.LocalExtras {
		extrasOut = append(extrasOut, deepCloneAny(le))
	}
	if len(extrasOut) > 0 {
		doc["extras"] = extrasOut
		doc["extras_source"] = sroot + "/extras"
	}

	// Plugins: Catalog enabled (+ locked upstream) + LocalPlugins, emitted in skillshare v2 schema
	wantPlugins := map[string]bool{}
	for _, p := range enabled.Plugins {
		wantPlugins[p] = true
	}
	hostTargetSet := map[string]bool{}
	for _, tn := range tnames {
		hostTargetSet[tn] = true
	}
	lockedPlugins := map[string]bool{}
	pluginPkgs := map[string]any{}
	compilePluginSpec := func(raw any) any {
		cloned := deepCloneAny(raw)
		if home != "" {
			cloned = substHome(cloned, home)
		}
		pm, ok := cloned.(map[string]any)
		if !ok {
			return cloned
		}
		delete(pm, "locked")
		// Keep bindings only for targets configured on this host; if catalog package has no bindings yet
		// and has a non-npm source, bind to claude when claude is enabled on this host.
		if bmap, ok := pm["bindings"].(map[string]any); ok && len(bmap) > 0 {
			filtered := map[string]any{}
			for bt, bv := range bmap {
				if hostTargetSet[bt] {
					filtered[bt] = bv
				}
			}
			pm["bindings"] = filtered
		} else if hostTargetSet["claude"] {
			if src, _ := pm["source"].(string); src != "" && !strings.HasPrefix(src, "npm:") {
				binding := map[string]any{"source": src, "sync": true}
				if plName, _ := pm["plugin"].(string); plName != "" {
					binding["plugin"] = plName
				}
				pm["bindings"] = map[string]any{"claude": binding}
			}
		}
		return pm
	}
	for _, item := range cat.Plugins {
		if (wantPlugins[item.Name] || item.Locked) && item.Raw != nil {
			pluginPkgs[item.Name] = compilePluginSpec(item.Raw)
			if item.Locked {
				lockedPlugins[item.Name] = true
			}
		}
	}
	for k, v := range ov.LocalPlugins {
		if lockedPlugins[k] {
			continue
		}
		pluginPkgs[k] = compilePluginSpec(v)
	}
	if len(pluginPkgs) > 0 {
		doc["plugins"] = map[string]any{
			"version":  2,
			"packages": pluginPkgs,
		}
	}

	// Skillshare native projects managed on this host (preserved via env-overrides/<host>.yaml)
	if len(ov.Projects) > 0 {
		projOut := map[string]any{}
		for pRoot, rawP := range ov.Projects {
			key := pRoot
			if home != "" {
				key = strings.ReplaceAll(key, "{home}", home)
			}
			projOut[key] = deepCloneAny(rawP)
		}
		doc["projects"] = projOut
	}

	// Preserve non-library extra_config keys (audit, hub, gitlab_hosts, etc.)
	for k, v := range ov.ExtraConfig {
		if _, reserved := doc[k]; !reserved {
			doc[k] = deepCloneAny(v)
		}
	}

	cfgBytes, err := encodeYAML(doc)
	if err != nil {
		return nil, nil, nil, err
	}
	return cfgBytes, selectedSkills, selectedAgents, nil
}

// BuiltinIdentityHookName is the canonical catalog/matrix hook name for Livery's
// verifiable agent identity & dynamic role/agent document injection hooks.
const BuiltinIdentityHookName = "livery-identity"

// BuiltinIdentityHookDescription describes the built-in Livery identity hook across all 4 harnesses.
const BuiltinIdentityHookDescription = "Livery verifiable agent identity & dynamic role/agent doc injection (Claude, Codex, AGY, OpenCode)"

// BuiltinIdentityHookSpec returns the canonical Skillshare catalog entry for `livery-identity`.
func BuiltinIdentityHookSpec() map[string]any {
	return map[string]any{
		"description": BuiltinIdentityHookDescription,
		"bindings": map[string]any{
			"claude": map[string]any{
				"events": map[string]any{
					"SessionStart": []any{
						map[string]any{
							"hooks": []any{
								map[string]any{
									"type":    "command",
									"command": "{home}/.local/bin/liv hook claude session-start",
									"timeout": 5,
								},
							},
						},
					},
					"UserPromptSubmit": []any{
						map[string]any{
							"hooks": []any{
								map[string]any{
									"type":    "command",
									"command": "{home}/.local/bin/liv hook claude user-prompt-submit",
									"timeout": 5,
								},
							},
						},
					},
				},
			},
			"codex": map[string]any{
				"events": map[string]any{
					"SessionStart": []any{
						map[string]any{
							"hooks": []any{
								map[string]any{
									"type":    "command",
									"command": "{home}/.local/bin/liv hook codex session-start",
									"timeout": 5,
								},
							},
						},
					},
					"UserPromptSubmit": []any{
						map[string]any{
							"hooks": []any{
								map[string]any{
									"type":    "command",
									"command": "{home}/.local/bin/liv hook codex user-prompt-submit",
									"timeout": 5,
								},
							},
						},
					},
				},
			},
		},
	}
}

// BuiltinIdentityHookItem returns the fallback built-in CatalogItem for `livery-identity`
// when it has not yet been written to catalog/skillshare/config.yaml.
func BuiltinIdentityHookItem() CatalogItem {
	return CatalogItem{
		Name:        BuiltinIdentityHookName,
		Category:    "hooks",
		Description: BuiltinIdentityHookDescription,
		Source:      "builtin",
		Raw:         BuiltinIdentityHookSpec(),
	}
}

func ensureBuiltinCatalogItems(cat *CatalogContents) *CatalogContents {
	if cat == nil {
		return nil
	}
	for _, h := range cat.Hooks {
		if h.Name == BuiltinIdentityHookName {
			return cat
		}
	}
	cat.Hooks = append(cat.Hooks, BuiltinIdentityHookItem())
	sort.Slice(cat.Hooks, func(i, j int) bool { return cat.Hooks[i].Name < cat.Hooks[j].Name })
	return cat
}

// EnsureCatalogIdentityHook materializes `hooks.entries.livery-identity` into
// `<dataHome>/catalog/skillshare/config.yaml` if not already present (and not provided
// by an upstream mounted source), so it also appears in the embedded Skillshare Library UI.
func EnsureCatalogIdentityHook(dataHome string) (bool, error) {
	cat := LoadCatalog(dataHome)
	for _, h := range cat.Hooks {
		if h.Name == BuiltinIdentityHookName && h.Source != "builtin" {
			return false, nil
		}
	}
	if err := EnsureCatalogInitialized(dataHome); err != nil {
		return false, err
	}
	cfgPath := CatalogConfigPath(dataHome)
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		return false, err
	}
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil || doc == nil {
		doc = map[string]any{}
	}
	hooksSec, _ := doc["hooks"].(map[string]any)
	if hooksSec == nil {
		hooksSec = map[string]any{}
		doc["hooks"] = hooksSec
	}
	entries, _ := hooksSec["entries"].(map[string]any)
	if entries == nil {
		entries = map[string]any{}
		hooksSec["entries"] = entries
	}
	if _, exists := entries[BuiltinIdentityHookName]; exists {
		return false, nil
	}
	entries[BuiltinIdentityHookName] = BuiltinIdentityHookSpec()
	out, err := encodeYAML(doc)
	if err != nil {
		return false, err
	}
	if err := os.WriteFile(cfgPath, out, 0o644); err != nil {
		return false, err
	}
	return true, nil
}

func resolveTargetLivBin(t *model.Target, home string) string {
	binDir := strings.TrimRight(t.BinDir, "/")
	if binDir == "" {
		binDir = "~/.local/bin"
	}
	if home != "" {
		if binDir == "~" {
			binDir = home
		} else if strings.HasPrefix(binDir, "~/") {
			binDir = home + binDir[1:]
		}
	}
	return binDir + "/liv"
}

func buildLiveryIdentitySkillshareHook(t *model.Target, tnames []string, home string) map[string]any {
	livBin := resolveTargetLivBin(t, home)
	bindings := map[string]any{}
	seen := map[string]bool{}
	for _, tn := range tnames {
		canon := tn
		if a, ok := HookAliases[tn]; ok {
			canon = a
		}
		if (canon != "claude" && canon != "codex") || seen[canon] {
			continue
		}
		seen[canon] = true
		bindings[canon] = map[string]any{
			"events": map[string]any{
				"SessionStart": []any{
					map[string]any{
						"hooks": []any{
							map[string]any{
								"type":    "command",
								"command": livBin + " hook " + canon + " session-start",
								"timeout": 5,
							},
						},
					},
				},
				"UserPromptSubmit": []any{
					map[string]any{
						"hooks": []any{
							map[string]any{
								"type":    "command",
								"command": livBin + " hook " + canon + " user-prompt-submit",
								"timeout": 5,
							},
						},
					},
				},
			},
		}
	}
	if len(bindings) == 0 {
		return nil
	}
	return map[string]any{
		"description": BuiltinIdentityHookDescription,
		"bindings":    bindings,
	}
}
