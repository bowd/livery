//go:build !noui

package ui

import (
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/bowd/livery/internal/fleet"
	"github.com/bowd/livery/internal/model"
	"github.com/bowd/livery/internal/remote"
	"github.com/bowd/livery/internal/skillshare"
)

type apiContextPayload struct {
	Current    string              `json:"current"`
	ActiveRepo string              `json:"active_repo"`
	Contexts   []model.ContextInfo `json:"contexts"`
}

func (s *Server) buildContextPayload() (apiContextPayload, error) {
	ctxName, repoRoot := s.activeContextState()
	cur, activeRepo, list, err := model.ListContextInfos(ctxName, repoRoot)
	if err != nil {
		return apiContextPayload{}, err
	}
	if activeRepo == "" {
		activeRepo = repoRoot
	}
	if list == nil {
		list = []model.ContextInfo{}
	}
	return apiContextPayload{
		Current:    cur,
		ActiveRepo: activeRepo,
		Contexts:   list,
	}, nil
}

// SwitchContext dynamically switches the Server to another named context, stopping any active
// skillshare UI slots and clearing all cached per-host probe/drift/sync state cleanly.
func (s *Server) SwitchContext(name string) (apiContextPayload, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return apiContextPayload{}, model.Errf("context name is required")
	}

	cfg, exists, err := model.LoadContexts()
	if err != nil {
		return apiContextPayload{}, err
	}

	var targetRoot string
	inConfig := false
	if entry := cfg.Contexts[name]; entry != nil && strings.TrimSpace(entry.Repo) != "" {
		targetRoot = model.ResolveContextPath(entry.Repo)
		inConfig = true
	} else if name == s.initialContext || (name == "personal" && s.initialRepoRoot != "") {
		targetRoot = s.initialRepoRoot
	} else {
		return apiContextPayload{}, model.Errf("unknown context %q", name)
	}

	if st, statErr := os.Stat(filepath.Join(targetRoot, "inventory.toml")); statErr != nil || st.IsDir() {
		return apiContextPayload{}, model.Errf("context %q repo %s is missing inventory.toml", name, targetRoot)
	}

	// Cancel pending slot sync timers from the previous context
	s.sseMu.Lock()
	for id, t := range s.slotTimers {
		t.Stop()
		delete(s.slotTimers, id)
	}
	s.sseMu.Unlock()

	// Stop all skillshare subprocess slots and point SlotManager at the new repo
	s.slots.SetRepoRoot(targetRoot)

	// Swap repoRoot + clear caches atomically under s.mu
	s.mu.Lock()
	s.repoRoot = targetRoot
	s.currentContext = name
	s.probeCache = map[string]remote.HostProbe{}
	s.driftCache = map[string]fleet.EnvDriftReport{}
	s.syncCache = map[string]SyncStatus{}
	s.unmanagedCache = map[string]fleet.UnmanagedReport{}
	s.mu.Unlock()

	// Keep contexts.toml `current` aligned when switching to a configured context
	if exists && inConfig && cfg.Current != name {
		cfg.Current = name
		_ = model.SaveContexts(cfg)
	}

	payload, err := s.buildContextPayload()
	if err != nil {
		return apiContextPayload{}, err
	}
	s.broadcastSSE("context-switched", map[string]any{
		"current":     payload.Current,
		"active_repo": payload.ActiveRepo,
	})
	return payload, nil
}

func (s *Server) apiContextsGet(w http.ResponseWriter) {
	payload, err := s.buildContextPayload()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, payload)
}

func (s *Server) apiContextsSwitch(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name string `json:"name"`
	}
	b, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err := json.Unmarshal(b, &in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	payload, err := s.SwitchContext(in.Name)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"current":     payload.Current,
		"active_repo": payload.ActiveRepo,
		"contexts":    payload.Contexts,
	})
}

func (s *Server) apiContextsUpsert(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name        string `json:"name"`
		Repo        string `json:"repo"`
		Description string `json:"description"`
		Switch      bool   `json:"switch"`
	}
	b, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err := json.Unmarshal(b, &in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	name := strings.TrimSpace(in.Name)
	repoPath := strings.TrimSpace(in.Repo)
	if err := model.ValidateContextName(name); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	if repoPath == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "repo path is required"})
		return
	}

	cfg, exists, err := model.LoadContexts()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	curRoot := s.currentRepoRoot()
	absNew := model.ResolveContextPath(repoPath)
	// When creating contexts.toml for the first time from the UI, preserve the currently open repo as "personal"
	// so the user can always switch back cleanly.
	if !exists && len(cfg.Contexts) == 0 && name != "personal" && curRoot != "" && filepath.Clean(absNew) != filepath.Clean(curRoot) {
		cfg.Contexts["personal"] = &model.ContextEntry{
			Name:        "personal",
			Repo:        curRoot,
			Description: "Default control plane",
		}
		if cfg.Current == "" {
			cfg.Current = "personal"
		}
	}
	cfg.Contexts[name] = &model.ContextEntry{
		Name:        name,
		Repo:        repoPath,
		Description: strings.TrimSpace(in.Description),
	}
	if err := model.SaveContexts(cfg); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}

	var payload apiContextPayload
	if in.Switch {
		payload, err = s.SwitchContext(name)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
	} else {
		payload, err = s.buildContextPayload()
		if err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
			return
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":          true,
		"current":     payload.Current,
		"active_repo": payload.ActiveRepo,
		"contexts":    payload.Contexts,
	})
}

// --- Catalog & Upstream Sources APIs ------------------------------------------------------------

func (s *Server) apiCatalogGet(w http.ResponseWriter) {
	repo, err := model.LoadRepo(s.currentRepoRoot())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	catSS := skillshare.LoadCatalogForRepo(repo)

	var prompts []map[string]any
	for idx, fid := range repo.SortedFragmentIDs() {
		f := repo.Fragments[fid]
		prompts = append(prompts, map[string]any{
			"id":        f.ID,
			"rank":      idx + 1,
			"area":      model.FragmentArea(f.ID),
			"providers": nonNilStrings(f.Providers),
			"scope":     f.Scope,
			"why":       f.Why,
			"source":    f.Source,
			"locked":    f.Locked,
		})
	}

	var pkeys []string
	for k := range repo.Profiles {
		pkeys = append(pkeys, k)
	}
	sort.Strings(pkeys)
	var profiles []map[string]any
	for _, k := range pkeys {
		pr := repo.Profiles[k]
		profiles = append(profiles, map[string]any{
			"id":          pr.ID,
			"description": pr.Description,
			"source":      pr.Source,
			"locked":      pr.Locked,
		})
	}

	var lkeys []string
	for k := range repo.Launchers {
		lkeys = append(lkeys, k)
	}
	sort.Strings(lkeys)
	var launchers []map[string]any
	for _, k := range lkeys {
		sp := repo.Launchers[k]
		launchers = append(launchers, map[string]any{
			"id":      sp.ID,
			"harness": sp.Harness,
			"profile": sp.Profile,
			"source":  sp.Source,
			"locked":  sp.Locked,
		})
	}

	srcs := repo.Sources
	if srcs == nil {
		srcs = []*model.MountedSource{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"sources":    srcs,
		"warnings":   nonNilStrings(repo.SourceWarnings),
		"skillshare": catSS,
		"skills":     catSS.Skills,
		"agents":     catSS.Agents,
		"extras":     catSS.Extras,
		"mcp":        catSS.MCP,
		"hooks":      catSS.Hooks,
		"plugins":    catSS.Plugins,
		"prompts":    nonNilSliceAny(prompts),
		"profiles":   nonNilSliceAny(profiles),
		"launchers":  nonNilSliceAny(launchers),
	})
}

func (s *Server) apiSourcesList(w http.ResponseWriter) {
	repo, err := model.LoadRepo(s.currentRepoRoot())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	srcs := repo.Sources
	if srcs == nil {
		srcs = []*model.MountedSource{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"sources":  srcs,
		"warnings": nonNilStrings(repo.SourceWarnings),
	})
}

func (s *Server) apiSourcesSync(w http.ResponseWriter) {
	repoRoot := s.currentRepoRoot()
	repo, err := model.LoadRepo(repoRoot)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	results := fleet.SyncSources(repo)
	allOK := true
	for _, r := range results {
		if !r.OK {
			allOK = false
		}
	}
	s.slots.InvalidatePreviewEnvs()
	s.invalidateSyncCache("")
	updatedRepo, _ := model.LoadRepo(repoRoot)
	var srcs []*model.MountedSource
	var warnings []string
	if updatedRepo != nil {
		srcs = updatedRepo.Sources
		warnings = updatedRepo.SourceWarnings
	}
	if srcs == nil {
		srcs = []*model.MountedSource{}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":       allOK,
		"results":  results,
		"sources":  srcs,
		"warnings": nonNilStrings(warnings),
	})
}

func (s *Server) apiSourcesPromote(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Source   string `json:"source"`
		Category string `json:"category"`
		Item     string `json:"item"`
		Branch   string `json:"branch"`
		Push     bool   `json:"push"`
	}
	b, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err := json.Unmarshal(b, &in); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	repo, err := model.LoadRepo(s.currentRepoRoot())
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": err.Error()})
		return
	}
	res, err := fleet.PromoteToSource(repo, strings.TrimSpace(in.Source), strings.TrimSpace(in.Category), strings.TrimSpace(in.Item), strings.TrimSpace(in.Branch), in.Push)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, res)
}
