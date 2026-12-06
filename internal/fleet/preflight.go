package fleet

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/bowd/livery/internal/model"
	"github.com/bowd/livery/internal/remote"
	"github.com/bowd/livery/internal/render"
	"gopkg.in/yaml.v3"
)

// PlanWarning describes a non-blocking preflight warning detected on a target
// before syncing (for example, a hook or MCP server referencing a script or binary
// that does not exist on the target host).
type PlanWarning struct {
	Kind    string `json:"kind"`             // "hook" | "mcp"
	Name    string `json:"name"`             // entry name (e.g. "herdr-agent-state", "basic-memory")
	Target  string `json:"target,omitempty"` // comma-separated harnesses (e.g. "claude, codex")
	Path    string `json:"path"`             // missing path on target (e.g. "~/.claude/hooks/herdr-agent-state.sh")
	Message string `json:"message"`          // human-readable warning
}

type commandFileRef struct {
	Kind   string // "hook" | "mcp"
	Name   string
	Target string
	Path   string
}

var scriptInterpreters = map[string]bool{
	"sh":        true,
	"bash":      true,
	"zsh":       true,
	"dash":      true,
	"ksh":       true,
	"fish":      true,
	"python":    true,
	"python3":   true,
	"node":      true,
	"bun":       true,
	"deno":      true,
	"ruby":      true,
	"perl":      true,
	"php":       true,
	"osascript": true,
}

// shellSplit splits a simple shell command string into tokens respecting single quotes,
// double quotes, and backslash escapes. Stops at shell operators (`&&`, `||`, `;`, `|`).
func shellSplit(cmd string) []string {
	var tokens []string
	var cur strings.Builder
	inToken := false
	inSingle := false
	inDouble := false
	escaped := false

	flush := func() {
		if inToken {
			tokens = append(tokens, cur.String())
			cur.Reset()
			inToken = false
		}
	}

	for i := 0; i < len(cmd); i++ {
		ch := cmd[i]
		if escaped {
			cur.WriteByte(ch)
			inToken = true
			escaped = false
			continue
		}
		if inSingle {
			if ch == '\'' {
				inSingle = false
			} else {
				cur.WriteByte(ch)
			}
			inToken = true
			continue
		}
		if inDouble {
			if ch == '"' {
				inDouble = false
			} else if ch == '\\' && i+1 < len(cmd) {
				next := cmd[i+1]
				if next == '"' || next == '\\' || next == '$' || next == '`' {
					i++
					cur.WriteByte(next)
				} else {
					cur.WriteByte(ch)
				}
			} else {
				cur.WriteByte(ch)
			}
			inToken = true
			continue
		}
		switch ch {
		case ' ', '\t', '\n', '\r':
			flush()
		case '\'':
			inSingle = true
			inToken = true
		case '"':
			inDouble = true
			inToken = true
		case '\\':
			escaped = true
			inToken = true
		case ';', '|', '&':
			flush()
			return tokens
		default:
			cur.WriteByte(ch)
			inToken = true
		}
	}
	flush()
	return tokens
}

func normalizeProbeCommandPath(raw string) (string, bool) {
	p := strings.TrimSpace(raw)
	if p == "" {
		return "", false
	}
	switch {
	case strings.HasPrefix(p, "{home}/"):
		p = "~/" + strings.TrimPrefix(p, "{home}/")
	case strings.HasPrefix(p, "$HOME/"):
		p = "~/" + strings.TrimPrefix(p, "$HOME/")
	case strings.HasPrefix(p, "${HOME}/"):
		p = "~/" + strings.TrimPrefix(p, "${HOME}/")
	}
	if !strings.HasPrefix(p, "~/") && !strings.HasPrefix(p, "/") {
		return "", false
	}
	// Ignore directory paths, shell wildcards/vars, /dev/*, and /usr/bin/env
	if strings.HasSuffix(p, "/") || strings.ContainsAny(p, "*?[]$`") {
		return "", false
	}
	if strings.HasPrefix(p, "/dev/") || p == "/usr/bin/env" || p == "/bin/env" {
		return "", false
	}
	return p, true
}

func isEnvAssignment(tok string) bool {
	eq := strings.IndexByte(tok, '=')
	if eq <= 0 {
		return false
	}
	for i := 0; i < eq; i++ {
		c := tok[i]
		isLetter := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_'
		isDigit := c >= '0' && c <= '9'
		if !isLetter && !(i > 0 && isDigit) {
			return false
		}
	}
	return true
}

// extractCommandFilePaths extracts local executable and script file paths from a hook
// or MCP command string. Returns nil for shell-guarded commands (`[ -f ... ] && ...`,
// `test -x ...`, `if ...`).
func extractCommandFilePaths(cmd string) []string {
	tokens := shellSplit(strings.TrimSpace(cmd))
	if len(tokens) == 0 {
		return nil
	}
	return extractArgvFilePaths(tokens)
}

func extractArgvFilePaths(tokens []string) []string {
	i := 0
	for i < len(tokens) && isEnvAssignment(tokens[i]) {
		i++
	}
	if i >= len(tokens) {
		return nil
	}
	first := tokens[i]
	// Respect explicit shell existence guards (`[ -f ... ] && ...`, `test ...`, `if ...`)
	if first == "[" || first == "[[" || first == "test" || first == "if" || first == "!" {
		return nil
	}

	// Unwrap `env [flags] [VAR=VAL ...] <cmd> ...`
	if filepath.Base(first) == "env" {
		j := i + 1
		for j < len(tokens) {
			t := tokens[j]
			if t == "--" {
				j++
				break
			}
			if t == "-u" || t == "-C" || t == "-S" {
				j += 2
				continue
			}
			if strings.HasPrefix(t, "-") || isEnvAssignment(t) {
				j++
				continue
			}
			break
		}
		if j < len(tokens) {
			return extractArgvFilePaths(tokens[j:])
		}
		return nil
	}

	var out []string
	seen := map[string]bool{}
	add := func(raw string) {
		if p, ok := normalizeProbeCommandPath(raw); ok && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}

	add(first)

	// If invoking a shell/script interpreter, also inspect the script file argument
	base := filepath.Base(first)
	if scriptInterpreters[base] {
		afterDoubleDash := false
		for j := i + 1; j < len(tokens); j++ {
			arg := tokens[j]
			if !afterDoubleDash {
				if arg == "--" {
					afterDoubleDash = true
					continue
				}
				// Inline code or module execution (`bash -c ...`, `python3 -m ...`, `node -e ...`)
				if arg == "-c" || arg == "-e" || arg == "-m" || arg == "-p" || arg == "-r" || arg == "--eval" || arg == "--print" {
					break
				}
				// Options that consume the next argument
				if arg == "-o" || arg == "+o" || arg == "-I" || arg == "-W" || arg == "-X" {
					j++
					continue
				}
				if strings.HasPrefix(arg, "-") || strings.HasPrefix(arg, "+") {
					continue
				}
			}
			add(arg)
			break
		}
	}
	return out
}

func collectRenderedCommandRefs(items []*render.Item) []commandFileRef {
	wantedPaths := map[string]bool{}
	for _, it := range items {
		if !it.IsEntry() && it.Path != "" {
			wantedPaths[it.Path] = true
		}
	}

	var refs []commandFileRef
	addCmd := func(kind, name, tgt, cmd string) {
		for _, p := range extractCommandFilePaths(cmd) {
			if wantedPaths[p] {
				continue
			}
			refs = append(refs, commandFileRef{Kind: kind, Name: name, Target: tgt, Path: p})
		}
	}
	addArgv := func(kind, name, tgt, cmd string, args []string) {
		if cmd == "" {
			return
		}
		argv := append([]string{cmd}, args...)
		for _, p := range extractArgvFilePaths(argv) {
			if wantedPaths[p] {
				continue
			}
			refs = append(refs, commandFileRef{Kind: kind, Name: name, Target: tgt, Path: p})
		}
	}

	for _, it := range items {
		switch it.Role {
		case "skillshare-config":
			var doc map[string]any
			if yaml.Unmarshal(it.Content, &doc) != nil || doc == nil {
				continue
			}
			if hooksSec, ok := doc["hooks"].(map[string]any); ok {
				if entries, ok := hooksSec["entries"].(map[string]any); ok {
					for hName, rawH := range entries {
						hm, _ := rawH.(map[string]any)
						bmap, _ := hm["bindings"].(map[string]any)
						for tgtName, rawB := range bmap {
							bm, _ := rawB.(map[string]any)
							evMap, _ := bm["events"].(map[string]any)
							for _, rawRules := range evMap {
								rules, _ := rawRules.([]any)
								for _, rawRule := range rules {
									rm, _ := rawRule.(map[string]any)
									if rm == nil {
										continue
									}
									if c, _ := rm["command"].(string); c != "" {
										addCmd("hook", hName, tgtName, c)
									}
									if hs, ok := rm["hooks"].([]any); ok {
										for _, rh := range hs {
											if hm2, ok := rh.(map[string]any); ok {
												if c, _ := hm2["command"].(string); c != "" {
													addCmd("hook", hName, tgtName, c)
												}
											}
										}
									}
								}
							}
						}
					}
				}
			}
			if mcpSec, ok := doc["mcp"].(map[string]any); ok {
				if servers, ok := mcpSec["servers"].(map[string]any); ok {
					for mName, rawM := range servers {
						mm, _ := rawM.(map[string]any)
						if mm == nil {
							continue
						}
						cmd, _ := mm["command"].(string)
						if cmd == "" {
							continue
						}
						var args []string
						if rawArgs, ok := mm["args"].([]any); ok {
							for _, a := range rawArgs {
								args = append(args, fmt.Sprint(a))
							}
						}
						addArgv("mcp", mName, "", cmd, args)
					}
				}
			}
		case "identity-hook":
			if it.Entry == "agy-hooks" {
				var doc map[string]any
				if json.Unmarshal(it.Content, &doc) == nil && doc != nil {
					if livMap, ok := doc["livery"].(map[string]any); ok {
						if list, ok := livMap["PreInvocation"].([]any); ok {
							for _, el := range list {
								if m, ok := el.(map[string]any); ok {
									if c, _ := m["command"].(string); c != "" {
										addCmd("hook", "livery-identity", "agy", c)
									}
								}
							}
						}
					}
				}
			}
		case "overlay-mcp":
			if it.Spec != nil {
				if servers, ok := it.Spec["servers"].(map[string]map[string]any); ok {
					for mName, sp := range servers {
						cmd, _ := sp["command"].(string)
						if cmd == "" {
							continue
						}
						var args []string
						if rawArgs, ok := sp["args"].([]any); ok {
							for _, a := range rawArgs {
								args = append(args, fmt.Sprint(a))
							}
						}
						addArgv("mcp", mName, it.Provider, cmd, args)
					}
				}
			}
		}
	}
	return refs
}

func uniqueProbePaths(refs []commandFileRef) []string {
	seen := map[string]bool{}
	var out []string
	for _, r := range refs {
		if !seen[r.Path] {
			seen[r.Path] = true
			out = append(out, r.Path)
		}
	}
	sort.Strings(out)
	return out
}

// probeMissingPathsFallback checks path existence over a lightweight POSIX sh call
// when a remote target is running an older `liv` binary that predates `probe_paths` in `state`.
func probeMissingPathsFallback(t *model.Target, home string, paths []string) map[string]string {
	if len(paths) == 0 {
		return nil
	}
	var lines []string
	for _, p := range paths {
		expanded := p
		if strings.HasPrefix(p, "~/") && home != "" {
			expanded = home + p[1:]
		}
		lines = append(lines, fmt.Sprintf(`[ -e %s ] || printf '%%s\n' %s`, shQuotePreflight(expanded), shQuotePreflight(p)))
	}
	out, err := remote.RunHostShell(t, strings.Join(lines, "\n"), 15*time.Second)
	if err != nil {
		return nil
	}
	res := map[string]string{}
	for _, p := range paths {
		res[p] = "ok"
	}
	for _, ln := range strings.Split(strings.TrimSpace(out), "\n") {
		ln = strings.TrimSpace(ln)
		if ln != "" {
			res[ln] = "missing"
		}
	}
	return res
}

func shQuotePreflight(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func buildPreflightWarnings(refs []commandFileRef, probeStatus map[string]string, home string) []PlanWarning {
	if len(refs) == 0 || len(probeStatus) == 0 {
		return nil
	}
	type warnKey struct {
		kind string
		name string
		path string
	}
	type aggWarn struct {
		kind    string
		name    string
		path    string
		targets map[string]bool
	}
	grouped := map[warnKey]*aggWarn{}
	var order []warnKey

	for _, r := range refs {
		st := probeStatus[r.Path]
		if st != "missing" {
			continue
		}
		k := warnKey{kind: r.Kind, name: r.Name, path: r.Path}
		ag, ok := grouped[k]
		if !ok {
			ag = &aggWarn{kind: r.Kind, name: r.Name, path: r.Path, targets: map[string]bool{}}
			grouped[k] = ag
			order = append(order, k)
		}
		if r.Target != "" {
			ag.targets[r.Target] = true
		}
	}

	sort.Slice(order, func(i, j int) bool {
		if order[i].kind != order[j].kind {
			return order[i].kind < order[j].kind
		}
		if order[i].name != order[j].name {
			return order[i].name < order[j].name
		}
		return order[i].path < order[j].path
	})

	warnings := make([]PlanWarning, 0, len(order))
	for _, k := range order {
		ag := grouped[k]
		var tgts []string
		for tn := range ag.targets {
			tgts = append(tgts, tn)
		}
		sort.Strings(tgts)
		tgtStr := strings.Join(tgts, ", ")
		displayPath := ag.path
		if home != "" && strings.HasPrefix(displayPath, "~/") {
			displayPath = home + displayPath[1:]
		}
		what := "file"
		if ag.kind == "mcp" {
			what = "command"
		}
		var msg string
		if tgtStr != "" {
			msg = fmt.Sprintf("%s %q (%s) references missing %s %s", ag.kind, ag.name, tgtStr, what, displayPath)
		} else {
			msg = fmt.Sprintf("%s %q references missing %s %s", ag.kind, ag.name, what, displayPath)
		}
		warnings = append(warnings, PlanWarning{
			Kind:    ag.kind,
			Name:    ag.name,
			Target:  tgtStr,
			Path:    ag.path,
			Message: msg,
		})
	}
	return warnings
}
