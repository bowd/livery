package identity

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/bowd/livery/internal/model"
)

// FindGitRoot walks upward from startDir looking for a .git directory or file (zero subprocesses).
func FindGitRoot(startDir string) string {
	dir := strings.TrimSpace(startDir)
	if dir == "" {
		return ""
	}
	abs, err := filepath.Abs(model.ExpandHome(dir))
	if err != nil {
		return ""
	}
	cur := abs
	for {
		if _, err := os.Stat(filepath.Join(cur, ".git")); err == nil {
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return ""
		}
		cur = parent
	}
}

func canonicalPath(p string) string {
	abs, err := filepath.Abs(model.ExpandHome(p))
	if err != nil {
		return filepath.Clean(p)
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		return real
	}
	return abs
}

// DiscoverDocs dynamically resolves role docs, agent docs, explicit doc_paths, and pending handoffs
// relative to [gitRepoRoot(cwd), cwd] plus optional Livery repo/fallback roots.
// Results are deduplicated by canonical realpath in deterministic priority order.
func DiscoverDocs(rec *Record, cwdOverride, repoRoot string) []DocRef {
	if rec == nil {
		return nil
	}
	effCWD := strings.TrimSpace(cwdOverride)
	if effCWD == "" {
		effCWD = strings.TrimSpace(rec.CWD)
	}
	if effCWD == "" {
		effCWD, _ = os.Getwd()
	}
	effCWD = model.ExpandHome(effCWD)

	var searchRoots []string
	seenRoot := map[string]bool{}
	addRoot := func(r string) {
		r = strings.TrimSpace(r)
		if r == "" {
			return
		}
		c := canonicalPath(r)
		if !seenRoot[c] {
			seenRoot[c] = true
			searchRoots = append(searchRoots, c)
		}
	}
	if gitRoot := FindGitRoot(effCWD); gitRoot != "" {
		addRoot(gitRoot)
	}
	addRoot(effCWD)

	var fallbackRoots []string
	seenFB := map[string]bool{}
	addFB := func(r string) {
		r = strings.TrimSpace(r)
		if r == "" {
			return
		}
		c := canonicalPath(r)
		if !seenFB[c] && !seenRoot[c] {
			seenFB[c] = true
			fallbackRoots = append(fallbackRoots, c)
		}
	}
	if strings.TrimSpace(repoRoot) != "" {
		addFB(repoRoot)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		addFB(filepath.Join(home, ".local", "share", "livery"))
	}

	var docs []DocRef
	seenFile := map[string]bool{}
	tryFile := func(path, layer, roleOrName string) {
		if strings.TrimSpace(path) == "" {
			return
		}
		abs := model.ExpandHome(path)
		st, err := os.Stat(abs)
		if err != nil || st.IsDir() {
			return
		}
		canon := canonicalPath(abs)
		if seenFile[canon] {
			return
		}
		b, err := os.ReadFile(abs)
		if err != nil {
			return
		}
		if len(b) > MaxDocBytes {
			b = b[:MaxDocBytes]
		}
		content := strings.TrimSpace(string(b))
		if content == "" {
			return
		}
		seenFile[canon] = true
		docs = append(docs, DocRef{
			Path:       abs,
			Layer:      layer,
			RoleOrName: roleOrName,
			Bytes:      len(b),
			SHA256:     sha256Hex(content),
			Content:    content,
		})
	}

	// 1. Per role (in declared order)
	for _, role := range rec.Roles {
		for _, root := range searchRoots {
			tryFile(filepath.Join(root, "docs", "roles", role+".md"), "repo-role", role)
			tryFile(filepath.Join(root, "docs", "agents", role+".md"), "repo-role", role)
			tryFile(filepath.Join(root, "roles", role+".md"), "repo-role", role)
			tryFile(filepath.Join(root, "agents", role+".md"), "repo-role", role)
		}
		for _, fb := range fallbackRoots {
			tryFile(filepath.Join(fb, "prompts", "roles", role+".md"), "livery-fallback", role)
			tryFile(filepath.Join(fb, "roles", role+".md"), "livery-fallback", role)
		}
	}

	// 2. Per named persistent agent
	if rec.Agent != "" {
		for _, root := range searchRoots {
			tryFile(filepath.Join(root, "docs", "agents", rec.Agent+".md"), "repo-agent", rec.Agent)
			tryFile(filepath.Join(root, "agents", rec.Agent+".md"), "repo-agent", rec.Agent)
		}
		for _, fb := range fallbackRoots {
			tryFile(filepath.Join(fb, "prompts", "agents", rec.Agent+".md"), "livery-fallback", rec.Agent)
			tryFile(filepath.Join(fb, "agents", rec.Agent+".md"), "livery-fallback", rec.Agent)
		}
	}

	// 3. Explicit doc_paths
	for _, dp := range rec.DocPaths {
		exp := model.ExpandHome(strings.TrimSpace(dp))
		if exp == "" {
			continue
		}
		if filepath.IsAbs(exp) {
			tryFile(exp, "explicit", filepath.Base(exp))
			continue
		}
		found := false
		for _, root := range searchRoots {
			cand := filepath.Join(root, exp)
			if st, err := os.Stat(cand); err == nil && !st.IsDir() {
				tryFile(cand, "explicit", dp)
				found = true
				break
			}
		}
		if !found && effCWD != "" {
			tryFile(filepath.Join(effCWD, exp), "explicit", dp)
		}
	}

	// 4. One-shot pending handoff (highest contextual value on fresh session rollover)
	if strings.TrimSpace(rec.PendingHandoff) != "" {
		tryFile(rec.PendingHandoff, "handoff", "handoff")
	}

	return docs
}

// BuildInjectionPayload compiles the compact Livery Identity header + discovered markdown documents
// and returns (payload, sha256Hex, usedHandoff).
func BuildInjectionPayload(rec *Record, docs []DocRef) (string, string, bool) {
	if rec == nil {
		return "", "", false
	}
	var b strings.Builder

	agentLabel := rec.Agent
	if agentLabel == "" {
		agentLabel = "ephemeral"
	}
	rolesCSV := strings.Join(rec.Roles, ",")
	fmt.Fprintf(&b, "<!-- livery-identity id=%s agent=%s roles=%s -->\n", rec.ID, agentLabel, rolesCSV)
	b.WriteString("## Livery Identity\n")

	harnessLabel := rec.Harness
	if rec.Profile != "" {
		harnessLabel += "/" + rec.Profile
	}
	roleSummary := "none"
	if len(rec.Roles) > 0 {
		quoted := make([]string, len(rec.Roles))
		for i, r := range rec.Roles {
			quoted[i] = "`" + r + "`"
		}
		roleSummary = strings.Join(quoted, ", ")
	}
	fmt.Fprintf(&b, "- **Identity**: `%s` (`%s`) · **Roles**: %s", agentLabel, rec.ID, roleSummary)
	if harnessLabel != "" {
		fmt.Fprintf(&b, " · **Harness**: `%s`", harnessLabel)
	}
	b.WriteByte('\n')

	if len(rec.Meta) > 0 {
		keys := make([]string, 0, len(rec.Meta))
		for k := range rec.Meta {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("`%s=%s`", k, formatMetaInline(rec.Meta[k])))
		}
		fmt.Fprintf(&b, "- **Meta**: %s\n", strings.Join(parts, ", "))
	}

	if len(docs) > 0 {
		paths := make([]string, 0, len(docs))
		for _, d := range docs {
			paths = append(paths, "`"+d.Path+"`")
		}
		fmt.Fprintf(&b, "- **Loaded Docs**: %s\n", strings.Join(paths, ", "))
	}
	b.WriteString("- **Self-Service**: `liv id whoami`, `liv id meta set <k> <v>`, `liv id docs`, `liv id handoff write` (identity name & roles are operator-controlled).\n")

	usedHandoff := false
	for _, d := range docs {
		b.WriteString("\n---\n")
		if d.Layer == "handoff" {
			usedHandoff = true
			fmt.Fprintf(&b, "<!-- source: %s (layer: handoff) -->\n## Session Handoff\n\n%s\n", d.Path, d.Content)
		} else {
			fmt.Fprintf(&b, "<!-- source: %s (layer: %s) -->\n%s\n", d.Path, d.Layer, d.Content)
		}
	}

	payload := b.String()
	return payload, sha256Hex(payload), usedHandoff
}

func formatMetaInline(v any) string {
	switch x := v.(type) {
	case string:
		return x
	default:
		b, err := json.Marshal(x)
		if err != nil {
			return fmt.Sprint(x)
		}
		return string(b)
	}
}
