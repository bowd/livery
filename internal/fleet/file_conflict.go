package fleet

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bowd/livery/internal/model"
	"github.com/bowd/livery/internal/remote"
	"github.com/bowd/livery/internal/render"
)

// FileDiffResult holds local Livery content vs live host content for one managed file path.
type FileDiffResult struct {
	Path        string `json:"path"`
	Role        string `json:"role,omitempty"`
	SourcePath  string `json:"source_path,omitempty"`
	CanPull     bool   `json:"can_pull"`
	HostExists  bool   `json:"host_exists"`
	RepoContent string `json:"repo_content"`
	HostContent string `json:"host_content"`
	RepoSHA     string `json:"repo_sha,omitempty"`
	HostSHA     string `json:"host_sha,omitempty"`
	LockSHA     string `json:"lock_sha,omitempty"`
}

// PullFileResult reports a surgical single-file pull from host -> Livery repo.
type PullFileResult struct {
	Path       string `json:"path"`
	SourcePath string `json:"source_path"`
	Bytes      int    `json:"bytes"`
	SHA256     string `json:"sha256"`
}

// pullableItemSource determines whether a rendered file maps 1:1 to a single editable
// source file in the Livery repo (e.g. a project overlay file or declarative agent TOML)
// so it can be pulled back cleanly without affecting any other files.
func pullableItemSource(it *render.Item) (string, bool) {
	if it == nil || it.Kind != "file" || len(it.Sources) != 1 {
		return "", false
	}
	src := strings.TrimSpace(it.Sources[0])
	if src == "" || strings.HasPrefix(src, "source:") || strings.Contains(src, "..") {
		return "", false
	}
	switch it.Role {
	case "overlay":
		if strings.HasPrefix(src, "projects/") {
			return src, true
		}
	case "agent-spec":
		if strings.HasPrefix(src, "agents/") {
			return src, true
		}
	}
	return "", false
}

func findRenderedItemForPath(repo *model.Repo, t *model.Target, targetPath string) (*render.Item, string, error) {
	rend, err := render.RenderTarget(repo, t)
	if err != nil {
		return nil, "", err
	}
	home := t.Home
	if home == "" {
		if resp, rerr := remote.RunAgent(t, remote.AgentRequest{Op: "state", Paths: []string{targetPath}}, 30*time.Second); rerr == nil && resp.OK {
			home = resp.Home
		}
	}
	if home != "" {
		render.FinalizeOverlayMCP(rend.Items, home)
		render.FinalizeSkillshareConfig(repo, t, rend.Items, home)
		render.FinalizeIdentityHooks(rend.Items, home)
	}
	wantNorm := collapseHome(targetPath, home)
	for _, it := range rend.Items {
		if it.IsEntry() {
			continue
		}
		if it.Path == targetPath || collapseHome(it.Path, home) == wantNorm {
			return it, home, nil
		}
	}
	return nil, home, nil
}

func sha256BytesHex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// stripManagedClaudeHeader removes Livery's auto-prepended HTML comment from CLAUDE*.md overlay files
// so pulling a host file back into `projects/<target>/<slug>/CLAUDE.md` doesn't duplicate the header.
func stripManagedClaudeHeader(srcPath string, data []byte) []byte {
	base := filepath.Base(srcPath)
	if !strings.HasPrefix(base, "CLAUDE") || !strings.HasSuffix(base, ".md") {
		return data
	}
	s := string(data)
	if strings.HasPrefix(s, "<!-- Managed by livery (") {
		if nl := strings.IndexByte(s, '\n'); nl >= 0 {
			return []byte(s[nl+1:])
		}
	}
	return data
}

// DiffTargetFile returns both the rendered Livery file and the live host file for a single path.
func DiffTargetFile(repo *model.Repo, t *model.Target, targetPath string) (*FileDiffResult, error) {
	it, home, err := findRenderedItemForPath(repo, t, targetPath)
	if err != nil {
		return nil, err
	}
	hostBytes, exists, err := remote.ReadTargetFile(t, targetPath)
	if err != nil {
		return nil, err
	}

	res := &FileDiffResult{
		Path:        targetPath,
		HostExists:  exists,
		HostContent: string(hostBytes),
	}
	if exists {
		res.HostSHA = sha256BytesHex(hostBytes)
	}
	if it != nil {
		res.Role = it.Role
		res.RepoContent = string(it.Content)
		res.RepoSHA = it.SHA()
		res.SourcePath, res.CanPull = pullableItemSource(it)
	}
	if lockAll, lerr := model.LoadLock(repo.Root); lerr == nil {
		if lt := lockAll[t.ID]; lt != nil {
			wantNorm := collapseHome(targetPath, home)
			for _, le := range lt.Items {
				if le.Path == targetPath || collapseHome(le.Path, home) == wantNorm {
					res.LockSHA = le.SHA256
					break
				}
			}
		}
	}
	return res, nil
}

// PullTargetFile surgically copies a single host file back into its Livery source path
// (e.g. `projects/<target>/<slug>/AGENTS.md`) and updates only that path's lock entry,
// leaving all other local repo files completely untouched.
func PullTargetFile(repo *model.Repo, t *model.Target, targetPath string) (*PullFileResult, error) {
	it, home, err := findRenderedItemForPath(repo, t, targetPath)
	if err != nil {
		return nil, err
	}
	if it == nil {
		return nil, fmt.Errorf("%s: path %q is not a rendered file on %s", t.ID, targetPath, t.ID)
	}
	srcRel, ok := pullableItemSource(it)
	if !ok {
		return nil, fmt.Errorf("%s: %q (%s) is compiled from multiple sources and cannot be pulled as a single file", t.ID, targetPath, it.Role)
	}
	hostBytes, exists, err := remote.ReadTargetFile(t, targetPath)
	if err != nil {
		return nil, err
	}
	if !exists {
		return nil, fmt.Errorf("%s: %q does not exist on target", t.ID, targetPath)
	}

	repoBytes := stripManagedClaudeHeader(srcRel, hostBytes)
	destAbs := filepath.Join(repo.Root, filepath.FromSlash(srcRel))
	if err := os.MkdirAll(filepath.Dir(destAbs), 0o755); err != nil {
		return nil, err
	}
	if err := os.WriteFile(destAbs, repoBytes, 0o644); err != nil {
		return nil, err
	}

	// Recompute rendered SHA (preserving header if CLAUDE*.md) and update only this entry in lock.toml
	renderedSHA := sha256BytesHex(hostBytes)
	if err := updateSingleLockEntry(repo.Root, t.ID, targetPath, home, renderedSHA, repo.HeadCommit()); err != nil {
		return nil, err
	}
	return &PullFileResult{
		Path:       targetPath,
		SourcePath: srcRel,
		Bytes:      len(repoBytes),
		SHA256:     renderedSHA,
	}, nil
}

func updateSingleLockEntry(repoRoot, targetID, targetPath, home, newSHA, commit string) error {
	lockAll, err := model.LoadLock(repoRoot)
	if err != nil {
		return err
	}
	lt := lockAll[targetID]
	if lt == nil {
		return nil
	}
	wantNorm := collapseHome(targetPath, home)
	now := time.Now().UTC().Format(time.RFC3339)
	updated := false
	for i := range lt.Items {
		if lt.Items[i].Path == targetPath || collapseHome(lt.Items[i].Path, home) == wantNorm {
			lt.Items[i].SHA256 = newSHA
			lt.Items[i].Commit = commit
			lt.Items[i].AppliedAt = now
			updated = true
		}
	}
	if !updated {
		return nil
	}
	lt.At = now
	return saveLockAll(repoRoot, lockAll)
}

// removeLockPaths deletes specific managed paths from lock.toml for targetID so Livery
// stops tracking them without retiring/deleting the live files on the host.
func removeLockPaths(repoRoot, targetID string, matchFn func(path string) bool) error {
	lockAll, err := model.LoadLock(repoRoot)
	if err != nil {
		return err
	}
	lt := lockAll[targetID]
	if lt == nil {
		return nil
	}
	kept := make([]model.LockEntry, 0, len(lt.Items))
	changed := false
	for _, le := range lt.Items {
		if matchFn(le.Path) {
			changed = true
			continue
		}
		kept = append(kept, le)
	}
	if !changed {
		return nil
	}
	lt.Items = kept
	lt.At = time.Now().UTC().Format(time.RFC3339)
	return saveLockAll(repoRoot, lockAll)
}

// UntrackOverlayFile removes a file from `projects/<target>/<slug>/project.toml`'s `files = [...]`
// AND removes its lock entry so Livery stops managing it without deleting the live file on the host.
func UntrackOverlayFile(repoRoot, targetID, slug, filename string) error {
	filename = strings.TrimSpace(filename)
	if filename == "" || strings.Contains(filename, "/") || strings.Contains(filename, "..") {
		return model.Errf("invalid overlay filename %q", filename)
	}
	repo, err := model.LoadRepo(repoRoot)
	if err != nil {
		return err
	}
	var ov *model.Overlay
	for _, cand := range repo.Overlays {
		if cand.Target == targetID && cand.Slug == slug {
			ov = cand
			break
		}
	}
	if ov == nil {
		return model.Errf("overlay %s/%s not found", targetID, slug)
	}
	newFiles := make([]string, 0, len(ov.Files))
	for _, f := range ov.Files {
		if f != filename {
			newFiles = append(newFiles, f)
		}
	}
	if err := SaveOverlaySpec(repoRoot, targetID, slug, ov.Path, ov.Why, ov.CodexTrust, ov.MCP, ov.Skills, newFiles); err != nil {
		return err
	}
	root := strings.TrimRight(ov.Path, "/")
	fullPath := root + "/" + filename
	return removeLockPaths(repoRoot, targetID, func(p string) bool {
		return p == fullPath
	})
}

// UntrackOverlayFileByTargetPath finds the project overlay owning targetPath on targetID and untracks it.
func UntrackOverlayFileByTargetPath(repo *model.Repo, t *model.Target, targetPath string) error {
	for _, ov := range repo.Overlays {
		if ov.Target != t.ID {
			continue
		}
		root := strings.TrimRight(ov.Path, "/")
		for _, fname := range ov.Files {
			if root+"/"+fname == targetPath {
				return UntrackOverlayFile(repo.Root, t.ID, ov.Slug, fname)
			}
		}
	}
	return fmt.Errorf("%s: %q is not a tracked project overlay file", t.ID, targetPath)
}

// SaveOverlaySpec writes `projects/<target>/<slug>/project.toml` cleanly.
func SaveOverlaySpec(repoRoot, targetID, slug, fsPath, why string, codexTrust bool, mcps, skills, files []string) error {
	slug = strings.TrimSpace(slug)
	fsPath = strings.TrimSpace(fsPath)
	if slug == "" || strings.Contains(slug, "/") || strings.Contains(slug, "..") {
		return model.Errf("invalid overlay slug %q", slug)
	}
	if fsPath == "" {
		return model.Errf("project path is required")
	}
	dir := filepath.Join(repoRoot, "projects", targetID, slug)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	cleanSlice := func(in []string) []string {
		seen := map[string]bool{}
		out := []string{}
		for _, s := range in {
			s = strings.TrimSpace(s)
			if s != "" && !seen[s] {
				seen[s] = true
				out = append(out, s)
			}
		}
		return out
	}
	var b strings.Builder
	b.WriteString("path = " + model.TomlScalar(fsPath) + "\n")
	if strings.TrimSpace(why) != "" {
		b.WriteString("why = " + model.TomlScalar(strings.TrimSpace(why)) + "\n")
	}
	b.WriteString("files = " + model.TomlScalar(cleanSlice(files)) + "\n")
	if cs := cleanSlice(skills); len(cs) > 0 {
		b.WriteString("skills = " + model.TomlScalar(cs) + "\n")
	}
	b.WriteString("mcp = " + model.TomlScalar(cleanSlice(mcps)) + "\n")
	b.WriteString("codex_trust = " + model.TomlScalar(codexTrust) + "\n")
	return os.WriteFile(filepath.Join(dir, "project.toml"), []byte(b.String()), 0o644)
}

// SaveOverlayFileContent creates or updates a tracked file inside `projects/<target>/<slug>/<filename>`
// and ensures it is listed in `project.toml`'s `files = [...]`.
func SaveOverlayFileContent(repoRoot, targetID, slug, filename, content string) error {
	filename = strings.TrimSpace(filename)
	if filename == "" || strings.Contains(filename, "/") || strings.Contains(filename, "..") || filename == "project.toml" {
		return model.Errf("invalid overlay filename %q", filename)
	}
	repo, err := model.LoadRepo(repoRoot)
	if err != nil {
		return err
	}
	var ov *model.Overlay
	for _, cand := range repo.Overlays {
		if cand.Target == targetID && cand.Slug == slug {
			ov = cand
			break
		}
	}
	if ov == nil {
		return model.Errf("overlay %s/%s not found", targetID, slug)
	}
	if err := os.WriteFile(filepath.Join(ov.Dir, filename), []byte(content), 0o644); err != nil {
		return err
	}
	found := false
	for _, f := range ov.Files {
		if f == filename {
			found = true
			break
		}
	}
	if !found {
		files := append(append([]string(nil), ov.Files...), filename)
		return SaveOverlaySpec(repoRoot, targetID, slug, ov.Path, ov.Why, ov.CodexTrust, ov.MCP, ov.Skills, files)
	}
	return nil
}

// RemoveOverlay deletes `projects/<target>/<slug>/` from the Livery repo and clears its
// lockfile entries so existing files on the host are left untouched.
func RemoveOverlay(repoRoot, targetID, slug string) error {
	repo, err := model.LoadRepo(repoRoot)
	if err != nil {
		return err
	}
	var ov *model.Overlay
	for _, cand := range repo.Overlays {
		if cand.Target == targetID && cand.Slug == slug {
			ov = cand
			break
		}
	}
	if ov == nil {
		return model.Errf("overlay %s/%s not found", targetID, slug)
	}
	root := strings.TrimRight(ov.Path, "/")
	if err := os.RemoveAll(ov.Dir); err != nil {
		return err
	}
	return removeLockPaths(repoRoot, targetID, func(p string) bool {
		return p == root || strings.HasPrefix(p, root+"/")
	})
}
