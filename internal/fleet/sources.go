package fleet

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/bowd/livery/internal/model"
	"github.com/bowd/livery/internal/skillshare"
	"gopkg.in/yaml.v3"
)

// SourceSyncResult reports the outcome of syncing one [sources.<name>] entry.
type SourceSyncResult struct {
	Name      string `json:"name"`
	Repo      string `json:"repo"`
	Kind      string `json:"kind"` // "local" | "git"
	Branch    string `json:"branch,omitempty"`
	LocalPath string `json:"local_path"`
	OK        bool   `json:"ok"`
	Status    string `json:"status"` // "cloned" | "updated" | "up-to-date" | "local" | "error"
	Commit    string `json:"commit,omitempty"`
	Message   string `json:"message,omitempty"`
	Error     string `json:"error,omitempty"`
}

// PromoteResult reports the outcome of promoting one local item onto a branch in an upstream source.
type PromoteResult struct {
	OK         bool     `json:"ok"`
	Source     string   `json:"source"`
	Category   string   `json:"category"`
	Item       string   `json:"item"`
	RepoPath   string   `json:"repo_path"`
	BaseBranch string   `json:"base_branch"`
	Branch     string   `json:"branch"`
	Commit     string   `json:"commit"`
	Pushed     bool     `json:"pushed"`
	Files      []string `json:"files"`
	NextSteps  []string `json:"next_steps"`
	PRCommand  string   `json:"pr_command,omitempty"`
	Message    string   `json:"message"`
}

// SyncSources clones or fast-forward pulls all remote/git [sources.*] into $XDG_STATE_HOME/livery/sources/<name>,
// and validates local-path sources without mutating user working trees.
func SyncSources(repo *model.Repo) []SourceSyncResult {
	if repo == nil || len(repo.Sources) == 0 {
		return []SourceSyncResult{}
	}
	results := make([]SourceSyncResult, 0, len(repo.Sources))
	for _, src := range repo.Sources {
		results = append(results, syncOneSource(repo.Root, src))
	}
	return results
}

func resolveGitCloneURL(repoRoot, rawRepo string) string {
	if model.IsRemoteRepoURL(rawRepo) {
		return rawRepo
	}
	expanded := model.ExpandHome(rawRepo)
	if !filepath.IsAbs(expanded) && repoRoot != "" {
		expanded = filepath.Join(repoRoot, expanded)
	}
	abs, err := filepath.Abs(expanded)
	if err != nil {
		abs = expanded
	}
	return "file://" + abs
}

func runGitCmd(dir string, args ...string) (string, error) {
	full := args
	if dir != "" {
		full = append([]string{"-C", dir}, args...)
	}
	cmd := exec.Command("git", full...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("git %s: %s", strings.Join(args, " "), strings.TrimSpace(string(out)))
	}
	return strings.TrimSpace(string(out)), nil
}

func gitShortHead(dir string) string {
	h, err := runGitCmd(dir, "rev-parse", "--short", "HEAD")
	if err != nil {
		return ""
	}
	return h
}

func syncOneSource(repoRoot string, src *model.MountedSource) SourceSyncResult {
	res := SourceSyncResult{
		Name:      src.Spec.Name,
		Repo:      src.Spec.Repo,
		Kind:      src.Kind,
		Branch:    src.Spec.Branch,
		LocalPath: src.LocalPath,
	}
	if src.Kind == "local" {
		if st, err := os.Stat(src.LocalPath); err != nil || !st.IsDir() {
			res.OK = false
			res.Status = "error"
			res.Error = fmt.Sprintf("local source path not found: %s", src.LocalPath)
			return res
		}
		res.OK = true
		res.Status = "local"
		res.Commit = gitShortHead(src.LocalPath)
		res.Message = "local path source available"
		return res
	}

	cacheDir := src.LocalPath
	cloneURL := resolveGitCloneURL(repoRoot, src.Spec.Repo)

	if _, err := os.Stat(filepath.Join(cacheDir, ".git")); os.IsNotExist(err) {
		if err := os.MkdirAll(filepath.Dir(cacheDir), 0o755); err != nil {
			res.Status = "error"
			res.Error = err.Error()
			return res
		}
		args := []string{"clone", "--depth", "1"}
		if src.Spec.Branch != "" {
			args = append(args, "--branch", src.Spec.Branch)
		}
		args = append(args, cloneURL, cacheDir)
		if _, err := runGitCmd("", args...); err != nil {
			res.Status = "error"
			res.Error = err.Error()
			return res
		}
		res.OK = true
		res.Status = "cloned"
		res.Commit = gitShortHead(cacheDir)
		res.Message = fmt.Sprintf("cloned %s -> %s", src.Spec.Repo, cacheDir)
		src.Available = true
		src.Commit = res.Commit
		return res
	}

	// Existing cache: verify clean working tree, switch to base branch if needed, fetch & fast-forward pull
	if status, err := runGitCmd(cacheDir, "status", "--porcelain"); err == nil && strings.TrimSpace(status) != "" {
		res.Status = "error"
		res.Error = fmt.Sprintf("cached source %s has uncommitted changes; clean or remove it before syncing", cacheDir)
		return res
	}

	// Ensure origin URL matches configured repo (in case inventory.toml was updated)
	_, _ = runGitCmd(cacheDir, "remote", "set-url", "origin", cloneURL)

	branch := src.Spec.Branch
	if branch == "" {
		if sym, err := runGitCmd(cacheDir, "symbolic-ref", "--short", "refs/remotes/origin/HEAD"); err == nil {
			branch = strings.TrimPrefix(sym, "origin/")
		}
	}
	if branch == "" {
		if cur, err := runGitCmd(cacheDir, "symbolic-ref", "--short", "HEAD"); err == nil {
			branch = cur
		}
	}

	before := gitShortHead(cacheDir)
	// Omit --depth 1 on subsequent fetches so Git fetches the delta linked to our shallow tip
	// and fast-forward merge succeeds without unrelated-histories errors.
	fetchArgs := []string{"fetch", "origin"}
	if branch != "" {
		fetchArgs = append(fetchArgs, branch)
	}
	if _, err := runGitCmd(cacheDir, fetchArgs...); err != nil {
		res.Status = "error"
		res.Error = err.Error()
		return res
	}

	if branch != "" {
		cur, _ := runGitCmd(cacheDir, "symbolic-ref", "--short", "HEAD")
		if cur != branch {
			if _, err := runGitCmd(cacheDir, "checkout", branch); err != nil {
				if _, berr := runGitCmd(cacheDir, "checkout", "-B", branch, "FETCH_HEAD"); berr != nil {
					res.Status = "error"
					res.Error = berr.Error()
					return res
				}
			}
		}
	}
	if _, err := runGitCmd(cacheDir, "merge", "--ff-only", "FETCH_HEAD"); err != nil {
		res.Status = "error"
		res.Error = fmt.Sprintf("fast-forward pull failed: %v", err)
		return res
	}

	after := gitShortHead(cacheDir)
	res.OK = true
	res.Commit = after
	if before != after {
		res.Status = "updated"
		res.Message = fmt.Sprintf("updated %s -> %s", before, after)
	} else {
		res.Status = "up-to-date"
		res.Message = fmt.Sprintf("up to date at %s", after)
	}
	src.Available = true
	src.Commit = after
	return res
}

// ParsePromoteItemRef parses "<category>:<name>" (e.g. "skill:my-tool", "fragment:style/concise").
func ParsePromoteItemRef(ref string) (category, itemName string, err error) {
	rawCat, rawItem, ok := strings.Cut(strings.TrimSpace(ref), ":")
	if !ok || strings.TrimSpace(rawCat) == "" || strings.TrimSpace(rawItem) == "" {
		return "", "", model.Errf("item must be in <category>:<name> format (e.g. skill:my-tool, mcp:github, hook:guard, plugin:foo, fragment:style/concise)")
	}
	cat := normalizePromoteCategory(rawCat)
	if cat == "" {
		return "", "", model.Errf("unsupported promote category %q (expected skill, mcp, hook, plugin, agent, extra, fragment, profile, or launcher)", rawCat)
	}
	return cat, strings.TrimSpace(rawItem), nil
}

func normalizePromoteCategory(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "skill", "skills":
		return "skill"
	case "mcp":
		return "mcp"
	case "hook", "hooks":
		return "hook"
	case "plugin", "plugins":
		return "plugin"
	case "agent", "agents":
		return "agent"
	case "extra", "extras":
		return "extra"
	case "fragment", "fragments", "prompt", "prompts":
		return "fragment"
	case "profile", "profiles":
		return "profile"
	case "launcher", "launchers":
		return "launcher"
	default:
		return ""
	}
}

func sanitizePromoteSlug(s string) string {
	var b strings.Builder
	prevDash := false
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		ok := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-'
		if ok {
			b.WriteRune(r)
			prevDash = (r == '-')
		} else if !prevDash {
			b.WriteByte('-')
			prevDash = true
		}
	}
	out := strings.Trim(b.String(), "-.")
	for strings.Contains(out, "..") {
		out = strings.ReplaceAll(out, "..", "-")
	}
	if out == "" {
		return "item"
	}
	return out
}

// PromoteToSource copies a local item (skill, mcp, hook, plugin, agent, extra, fragment, profile, launcher)
// into an upstream source checkout, commits cleanly on a new branch (never mutating main/base branch),
// optionally pushes the branch, and returns the branch, commit, and next-step PR instructions.
func PromoteToSource(repo *model.Repo, sourceName, category, itemName, branchName string, push bool) (*PromoteResult, error) {
	if repo == nil {
		return nil, model.Errf("repo is nil")
	}
	cat := normalizePromoteCategory(category)
	if cat == "" {
		return nil, model.Errf("unsupported promote category %q", category)
	}
	itemName = strings.TrimSpace(itemName)
	if itemName == "" {
		return nil, model.Errf("item name is required")
	}
	if cat == "skill" {
		itemName = model.NormalizeSkillName(itemName)
	}

	var src *model.MountedSource
	for _, s := range repo.Sources {
		if s.Spec.Name == sourceName {
			src = s
			break
		}
	}
	if src == nil {
		return nil, model.Errf("unknown upstream source %q (check [sources.*] in inventory.toml)", sourceName)
	}
	if !src.Available {
		if src.Kind == "git" {
			syncRes := syncOneSource(repo.Root, src)
			if !syncRes.OK {
				return nil, model.Errf("failed to sync source %q before promote: %s", sourceName, syncRes.Error)
			}
		} else {
			return nil, model.Errf("source %q path not available: %s", sourceName, src.LocalPath)
		}
	}

	dstRoot := src.LocalPath
	if _, err := os.Stat(filepath.Join(dstRoot, ".git")); err != nil {
		return nil, model.Errf("upstream source %q at %s is not a git repository", sourceName, dstRoot)
	}
	if st, err := runGitCmd(dstRoot, "status", "--porcelain"); err == nil && strings.TrimSpace(st) != "" {
		return nil, model.Errf("upstream source %q at %s has uncommitted changes; commit or stash them before promoting", sourceName, dstRoot)
	}

	// Verify the local item exists in repo.Root BEFORE branching
	localPlan, err := prepareLocalPromoteItem(repo.Root, cat, itemName)
	if err != nil {
		return nil, err
	}

	// Determine base branch (never commit directly onto baseBranch / main / master)
	origBranch, err := runGitCmd(dstRoot, "symbolic-ref", "--short", "HEAD")
	if err != nil || origBranch == "" {
		return nil, model.Errf("upstream source %q is in detached HEAD state; checkout a branch first", sourceName)
	}
	baseBranch := origBranch
	if src.Spec.Branch != "" && origBranch != src.Spec.Branch {
		if _, cerr := runGitCmd(dstRoot, "checkout", src.Spec.Branch); cerr == nil {
			baseBranch = src.Spec.Branch
		}
	}

	targetBranch := strings.TrimSpace(branchName)
	if targetBranch == "" {
		targetBranch = fmt.Sprintf("livery/promote-%s-%s", cat, sanitizePromoteSlug(itemName))
	}
	if targetBranch == "main" || targetBranch == "master" || targetBranch == baseBranch {
		return nil, model.Errf("refusing to promote directly onto protected branch %q; use a feature branch", targetBranch)
	}
	if _, err := runGitCmd(dstRoot, "show-ref", "--verify", "--quiet", "refs/heads/"+targetBranch); err == nil {
		return nil, model.Errf("branch %q already exists in %s (pass --branch <name> to choose another branch)", targetBranch, dstRoot)
	}

	// Create clean branch from baseBranch
	if _, err := runGitCmd(dstRoot, "checkout", "-b", targetBranch); err != nil {
		return nil, err
	}
	rollback := func() {
		_, _ = runGitCmd(dstRoot, "reset", "--hard", "HEAD")
		_, _ = runGitCmd(dstRoot, "clean", "-fd")
		_, _ = runGitCmd(dstRoot, "checkout", baseBranch)
		_, _ = runGitCmd(dstRoot, "branch", "-D", targetBranch)
	}

	// Apply copied files / config mutations into dstRoot
	copiedFiles, err := localPlan.apply(dstRoot)
	if err != nil {
		rollback()
		return nil, err
	}
	if len(copiedFiles) == 0 {
		rollback()
		return nil, model.Errf("no files produced when promoting %s:%s", cat, itemName)
	}

	addArgs := append([]string{"add", "--"}, copiedFiles...)
	if _, err := runGitCmd(dstRoot, addArgs...); err != nil {
		rollback()
		return nil, err
	}
	if _, err := runGitCmd(dstRoot, "diff", "--cached", "--quiet"); err == nil {
		rollback()
		return nil, model.Errf("no changes to promote: upstream source %q already matches local %s:%s", sourceName, cat, itemName)
	}

	commitMsg := fmt.Sprintf("Promote %s:%s", cat, itemName)
	commitArgs := []string{}
	if name, _ := runGitCmd(dstRoot, "config", "user.name"); strings.TrimSpace(name) == "" {
		commitArgs = append(commitArgs, "-c", "user.name=livery")
	}
	if email, _ := runGitCmd(dstRoot, "config", "user.email"); strings.TrimSpace(email) == "" {
		commitArgs = append(commitArgs, "-c", "user.email=livery@local")
	}
	commitArgs = append(commitArgs, "commit", "-m", commitMsg)
	if _, err := runGitCmd(dstRoot, commitArgs...); err != nil {
		rollback()
		return nil, err
	}
	commitSHA := gitShortHead(dstRoot)

	remoteURL, _ := runGitCmd(dstRoot, "remote", "get-url", "origin")
	pushed := false
	if push {
		if strings.TrimSpace(remoteURL) == "" {
			_, _ = runGitCmd(dstRoot, "checkout", baseBranch)
			return nil, model.Errf("committed %s on branch %q, but source %q has no origin remote to push to", commitSHA, targetBranch, sourceName)
		}
		// Never force-push!
		if _, err := runGitCmd(dstRoot, "push", "-u", "origin", targetBranch); err != nil {
			_, _ = runGitCmd(dstRoot, "checkout", baseBranch)
			return nil, model.Errf("committed %s on branch %q, but push failed: %v", commitSHA, targetBranch, err)
		}
		pushed = true
	}

	// Switch back to baseBranch so upstream checkout stays cleanly on baseBranch while targetBranch holds the commit!
	_, _ = runGitCmd(dstRoot, "checkout", baseBranch)

	prCmd := fmt.Sprintf("gh pr create --head %s --base %s --title %q --body %q",
		targetBranch, baseBranch, commitMsg, fmt.Sprintf("Promoted `%s:%s` via `liv source promote`.", cat, itemName))
	var nextSteps []string
	if !pushed {
		if remoteURL != "" {
			nextSteps = append(nextSteps, fmt.Sprintf("git -C %s push -u origin %s", dstRoot, targetBranch))
		} else {
			nextSteps = append(nextSteps, fmt.Sprintf("git -C %s log -1 %s", dstRoot, targetBranch))
		}
	}
	if remoteURL != "" {
		nextSteps = append(nextSteps, fmt.Sprintf("cd %s && %s", dstRoot, prCmd))
	}

	return &PromoteResult{
		OK:         true,
		Source:     sourceName,
		Category:   cat,
		Item:       itemName,
		RepoPath:   dstRoot,
		BaseBranch: baseBranch,
		Branch:     targetBranch,
		Commit:     commitSHA,
		Pushed:     pushed,
		Files:      copiedFiles,
		NextSteps:  nextSteps,
		PRCommand:  prCmd,
		Message:    fmt.Sprintf("Promoted %s:%s to %s on branch %s (commit %s)", cat, itemName, sourceName, targetBranch, commitSHA),
	}, nil
}

type promotePlan struct {
	apply func(dstRoot string) ([]string, error)
}

func prepareLocalPromoteItem(localRoot, cat, itemName string) (*promotePlan, error) {
	localCat := skillshare.LoadCatalogLocal(localRoot)

	switch cat {
	case "skill":
		for _, rs := range localCat.Skills {
			if rs.Name == itemName {
				rsCopy := rs
				return &promotePlan{
					apply: func(dstRoot string) ([]string, error) {
						rel := filepath.Join("catalog", "skillshare", "skills", filepath.FromSlash(rsCopy.RelPath))
						dstDir := filepath.Join(dstRoot, rel)
						_ = os.RemoveAll(dstDir)
						if err := skillshare.CopyTree(rsCopy.Dir, dstDir); err != nil {
							return nil, err
						}
						return []string{filepath.ToSlash(rel)}, nil
					},
				}, nil
			}
		}
		return nil, model.Errf("local skill %q not found in %s", itemName, skillshare.CatalogSkillsDir(localRoot))

	case "agent":
		for _, ag := range localCat.Agents {
			if ag.Name == itemName {
				agCopy := ag
				return &promotePlan{
					apply: func(dstRoot string) ([]string, error) {
						rel := filepath.Join("catalog", "skillshare", "agents", filepath.FromSlash(agCopy.RelPath))
						dstPath := filepath.Join(dstRoot, rel)
						st, err := os.Stat(agCopy.Dir)
						if err != nil {
							return nil, err
						}
						if st.IsDir() {
							_ = os.RemoveAll(dstPath)
							if err := skillshare.CopyTree(agCopy.Dir, dstPath); err != nil {
								return nil, err
							}
						} else {
							if err := copySingleFile(agCopy.Dir, dstPath, st.Mode().Perm()); err != nil {
								return nil, err
							}
						}
						return []string{filepath.ToSlash(rel)}, nil
					},
				}, nil
			}
		}
		return nil, model.Errf("local agent %q not found in %s", itemName, skillshare.CatalogAgentsDir(localRoot))

	case "mcp":
		for _, item := range localCat.MCP {
			if item.Name == itemName && item.Raw != nil {
				rawCopy := item.Raw
				return &promotePlan{
					apply: func(dstRoot string) ([]string, error) {
						return upsertUpstreamCatalogYAML(dstRoot, func(doc map[string]any) {
							mcpSec, _ := doc["mcp"].(map[string]any)
							if mcpSec == nil {
								mcpSec = map[string]any{}
								doc["mcp"] = mcpSec
							}
							srvs, _ := mcpSec["servers"].(map[string]any)
							if srvs == nil {
								srvs = map[string]any{}
								mcpSec["servers"] = srvs
							}
							cloned := deepCloneYAMLMap(rawCopy)
							if _, has := cloned["targets"]; !has {
								cloned["targets"] = []any{}
							}
							srvs[itemName] = cloned
						})
					},
				}, nil
			}
		}
		legacyPath := filepath.Join(localRoot, "mcp", itemName+".toml")
		if _, err := os.Stat(legacyPath); err == nil {
			return &promotePlan{
				apply: func(dstRoot string) ([]string, error) {
					rel := filepath.Join("mcp", itemName+".toml")
					if err := copySingleFile(legacyPath, filepath.Join(dstRoot, rel), 0o644); err != nil {
						return nil, err
					}
					return []string{filepath.ToSlash(rel)}, nil
				},
			}, nil
		}
		return nil, model.Errf("local MCP server %q not found in catalog or mcp/", itemName)

	case "hook":
		for _, item := range localCat.Hooks {
			if item.Name == itemName && item.Raw != nil {
				rawCopy := item.Raw
				return &promotePlan{
					apply: func(dstRoot string) ([]string, error) {
						return upsertUpstreamCatalogYAML(dstRoot, func(doc map[string]any) {
							hooksSec, _ := doc["hooks"].(map[string]any)
							if hooksSec == nil {
								hooksSec = map[string]any{}
								doc["hooks"] = hooksSec
							}
							ents, _ := hooksSec["entries"].(map[string]any)
							if ents == nil {
								ents = map[string]any{}
								hooksSec["entries"] = ents
							}
							ents[itemName] = deepCloneYAMLMap(rawCopy)
						})
					},
				}, nil
			}
		}
		legacyPath := filepath.Join(localRoot, "hooks", itemName+".toml")
		if _, err := os.Stat(legacyPath); err == nil {
			return &promotePlan{
				apply: func(dstRoot string) ([]string, error) {
					rel := filepath.Join("hooks", itemName+".toml")
					if err := copySingleFile(legacyPath, filepath.Join(dstRoot, rel), 0o644); err != nil {
						return nil, err
					}
					files := []string{filepath.ToSlash(rel)}
					if data, merr := model.LoadTOMLMap(legacyPath); merr == nil {
						if sc, _ := data["script"].(string); sc != "" && !strings.Contains(sc, "/") {
							srcScript := filepath.Join(localRoot, "hooks", "scripts", sc)
							if st, serr := os.Stat(srcScript); serr == nil {
								srel := filepath.Join("hooks", "scripts", sc)
								if err := copySingleFile(srcScript, filepath.Join(dstRoot, srel), st.Mode().Perm()); err != nil {
									return nil, err
								}
								files = append(files, filepath.ToSlash(srel))
							}
						}
					}
					return files, nil
				},
			}, nil
		}
		return nil, model.Errf("local hook %q not found in catalog or hooks/", itemName)

	case "plugin":
		for _, item := range localCat.Plugins {
			if item.Name == itemName && item.Raw != nil {
				rawCopy := item.Raw
				return &promotePlan{
					apply: func(dstRoot string) ([]string, error) {
						return upsertUpstreamCatalogYAML(dstRoot, func(doc map[string]any) {
							plSec, _ := doc["plugins"].(map[string]any)
							if plSec == nil {
								plSec = map[string]any{"version": 2}
								doc["plugins"] = plSec
							}
							if _, hasVer := plSec["version"]; !hasVer {
								plSec["version"] = 2
							}
							pkgs, _ := plSec["packages"].(map[string]any)
							if pkgs == nil {
								pkgs = map[string]any{}
								plSec["packages"] = pkgs
							}
							cloned := deepCloneYAMLMap(rawCopy)
							cloned["bindings"] = map[string]any{}
							pkgs[itemName] = cloned
						})
					},
				}, nil
			}
		}
		return nil, model.Errf("local plugin %q not found in catalog/skillshare/config.yaml", itemName)

	case "extra":
		var foundItem *skillshare.CatalogItem
		for i := range localCat.Extras {
			if localCat.Extras[i].Name == itemName {
				foundItem = &localCat.Extras[i]
				break
			}
		}
		localExtraDir := filepath.Join(skillshare.CatalogExtrasDir(localRoot), itemName)
		_, dirErr := os.Stat(localExtraDir)
		if foundItem == nil && dirErr != nil {
			return nil, model.Errf("local extra %q not found in catalog/skillshare/", itemName)
		}
		return &promotePlan{
			apply: func(dstRoot string) ([]string, error) {
				var files []string
				if dirErr == nil {
					rel := filepath.Join("catalog", "skillshare", "extras", itemName)
					dstDir := filepath.Join(dstRoot, rel)
					_ = os.RemoveAll(dstDir)
					if err := skillshare.CopyTree(localExtraDir, dstDir); err != nil {
						return nil, err
					}
					files = append(files, filepath.ToSlash(rel))
				}
				if foundItem != nil && foundItem.Raw != nil {
					yamlFiles, err := upsertUpstreamCatalogYAML(dstRoot, func(doc map[string]any) {
						exList, _ := doc["extras"].([]any)
						cloned := deepCloneYAMLMap(foundItem.Raw)
						replaced := false
						for i, rv := range exList {
							if em, ok := rv.(map[string]any); ok && strings.TrimSpace(fmt.Sprint(em["name"])) == itemName {
								exList[i] = cloned
								replaced = true
								break
							}
						}
						if !replaced {
							exList = append(exList, cloned)
						}
						doc["extras"] = exList
					})
					if err != nil {
						return nil, err
					}
					files = append(files, yamlFiles...)
				}
				return files, nil
			},
		}, nil

	case "fragment":
		srcPath := filepath.Join(localRoot, "prompts", "fragments", filepath.FromSlash(itemName)+".md")
		if _, err := os.Stat(srcPath); err != nil {
			return nil, model.Errf("local prompt fragment %q not found at prompts/fragments/%s.md", itemName, itemName)
		}
		return &promotePlan{
			apply: func(dstRoot string) ([]string, error) {
				rel := filepath.Join("prompts", "fragments", filepath.FromSlash(itemName)+".md")
				if err := copySingleFile(srcPath, filepath.Join(dstRoot, rel), 0o644); err != nil {
					return nil, err
				}
				return []string{filepath.ToSlash(rel)}, nil
			},
		}, nil

	case "profile":
		srcPath := filepath.Join(localRoot, "profiles", itemName+".toml")
		if _, err := os.Stat(srcPath); err != nil {
			return nil, model.Errf("local profile %q not found at profiles/%s.toml", itemName, itemName)
		}
		return &promotePlan{
			apply: func(dstRoot string) ([]string, error) {
				rel := filepath.Join("profiles", itemName+".toml")
				if err := copySingleFile(srcPath, filepath.Join(dstRoot, rel), 0o644); err != nil {
					return nil, err
				}
				return []string{filepath.ToSlash(rel)}, nil
			},
		}, nil

	case "launcher":
		srcPath := filepath.Join(localRoot, "launchers", itemName+".toml")
		if _, err := os.Stat(srcPath); err != nil {
			return nil, model.Errf("local launcher %q not found at launchers/%s.toml", itemName, itemName)
		}
		return &promotePlan{
			apply: func(dstRoot string) ([]string, error) {
				rel := filepath.Join("launchers", itemName+".toml")
				if err := copySingleFile(srcPath, filepath.Join(dstRoot, rel), 0o644); err != nil {
					return nil, err
				}
				return []string{filepath.ToSlash(rel)}, nil
			},
		}, nil
	}

	return nil, model.Errf("unsupported promote category %q", cat)
}

func copySingleFile(src, dst string, mode os.FileMode) error {
	b, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	if mode == 0 {
		mode = 0o644
	}
	return os.WriteFile(dst, b, mode)
}

func deepCloneYAMLMap(m map[string]any) map[string]any {
	b, err := yaml.Marshal(m)
	if err != nil {
		out := make(map[string]any, len(m))
		for k, v := range m {
			out[k] = v
		}
		return out
	}
	var out map[string]any
	if yaml.Unmarshal(b, &out) != nil || out == nil {
		out = map[string]any{}
	}
	return out
}

func upsertUpstreamCatalogYAML(dstRoot string, mutate func(doc map[string]any)) ([]string, error) {
	rel := filepath.Join("catalog", "skillshare", "config.yaml")
	cfgPath := filepath.Join(dstRoot, rel)
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		return nil, err
	}
	var doc map[string]any
	if b, err := os.ReadFile(cfgPath); err == nil {
		_ = yaml.Unmarshal(b, &doc)
	}
	if doc == nil {
		doc = map[string]any{
			"mode":    "merge",
			"sources": map[string]any{"skills": "skills"},
			"targets": map[string]any{},
		}
	}
	mutate(doc)
	out, err := skillshare.EncodeYAML(doc)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(cfgPath, out, 0o644); err != nil {
		return nil, err
	}
	return []string{filepath.ToSlash(rel)}, nil
}
