package cli

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"

	"github.com/bowd/livery/internal/fleet"
	"github.com/bowd/livery/internal/model"
)

// extractGlobalContext strips ONLY leading `-c <name>` / `--context <name>` flags before the subcommand.
// It stops at the first non-context token, so harness passthrough args like `liv claude gateway -c foo`
// are NEVER touched.
func extractGlobalContext(args []string) (ctxName string, rest []string, err error) {
	i := 0
	for i < len(args) {
		a := args[i]
		if a == "-c" || a == "--context" {
			if i+1 >= len(args) || strings.TrimSpace(args[i+1]) == "" {
				return "", nil, fmt.Errorf("missing context name after %s", a)
			}
			ctxName = strings.TrimSpace(args[i+1])
			i += 2
			continue
		}
		if strings.HasPrefix(a, "--context=") {
			val := strings.TrimSpace(strings.TrimPrefix(a, "--context="))
			if val == "" {
				return "", nil, fmt.Errorf("missing context name in %s", a)
			}
			ctxName = val
			i++
			continue
		}
		if strings.HasPrefix(a, "-c=") {
			val := strings.TrimSpace(strings.TrimPrefix(a, "-c="))
			if val == "" {
				return "", nil, fmt.Errorf("missing context name in %s", a)
			}
			ctxName = val
			i++
			continue
		}
		break
	}
	return ctxName, args[i:], nil
}

// --- Named Contexts (`liv ctx`) -----------------------------------------------------------------

func cmdCtx(args []string) int {
	if len(args) == 0 {
		return cmdCtxList(nil)
	}
	sub := args[0]
	rest := args[1:]
	switch sub {
	case "-h", "--help", "help":
		fmt.Print(`usage: liv ctx [list|use|add|rm|show]

Commands:
  liv ctx [list] [--json]                         list configured contexts (* marks active)
  liv ctx use <name>                              switch active default context in contexts.toml
  liv ctx add <name> <repo-path> [--description "..."] [--use]
                                                  add or update a named context
  liv ctx rm <name>                               remove a context from contexts.toml
  liv ctx show [name]                             print resolved repo path for active or named context
`)
		return 0
	case "list", "ls":
		return cmdCtxList(rest)
	case "--json":
		return cmdCtxList(args)
	case "use":
		if len(rest) != 1 {
			fmt.Fprintln(os.Stderr, "usage: liv ctx use <name>")
			return 2
		}
		name := strings.TrimSpace(rest[0])
		cfg, _, err := model.LoadContexts()
		if err != nil {
			fmt.Fprintln(os.Stderr, "liv ctx:", err)
			return 1
		}
		entry, ok := cfg.Contexts[name]
		if !ok || entry == nil {
			fmt.Fprintf(os.Stderr, "liv ctx: unknown context %q (add it via `liv ctx add %s <repo-path>`)\n", name, name)
			return 1
		}
		cfg.Current = name
		if err := model.SaveContexts(cfg); err != nil {
			fmt.Fprintln(os.Stderr, "liv ctx:", err)
			return 1
		}
		fmt.Printf("Switched context to %s (%s)\n", name, model.ResolveContextPath(entry.Repo))
		return 0

	case "add", "set":
		return cmdCtxAdd(rest)

	case "rm", "remove", "delete":
		if len(rest) != 1 {
			fmt.Fprintln(os.Stderr, "usage: liv ctx rm <name>")
			return 2
		}
		name := strings.TrimSpace(rest[0])
		cfg, exists, err := model.LoadContexts()
		if err != nil {
			fmt.Fprintln(os.Stderr, "liv ctx:", err)
			return 1
		}
		if !exists || cfg.Contexts[name] == nil {
			fmt.Fprintf(os.Stderr, "liv ctx: unknown context %q\n", name)
			return 1
		}
		delete(cfg.Contexts, name)
		if cfg.Current == name {
			if cfg.Contexts["personal"] != nil {
				cfg.Current = "personal"
			} else {
				cfg.Current = ""
			}
		}
		if err := model.SaveContexts(cfg); err != nil {
			fmt.Fprintln(os.Stderr, "liv ctx:", err)
			return 1
		}
		fmt.Printf("Removed context %s\n", name)
		return 0

	case "show":
		if len(rest) > 1 {
			fmt.Fprintln(os.Stderr, "usage: liv ctx show [name]")
			return 2
		}
		want := cliContextOverride
		if len(rest) == 1 {
			want = strings.TrimSpace(rest[0])
		}
		root, _, err := model.ResolveContextRepo(want, "")
		if err != nil {
			fmt.Fprintln(os.Stderr, "liv ctx:", err)
			return 1
		}
		fmt.Println(root)
		return 0

	default:
		fmt.Fprintf(os.Stderr, "liv ctx: unknown subcommand %q (expected list, use, add, rm, show)\n", sub)
		return 2
	}
}

func cmdCtxList(args []string) int {
	fs := flag.NewFlagSet("ctx list", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	current, activeRepo, infos, err := model.ListContextInfos(cliContextOverride, "")
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv ctx:", err)
		return 1
	}
	if *asJSON {
		if infos == nil {
			infos = []model.ContextInfo{}
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(map[string]any{
			"current":     current,
			"active_repo": activeRepo,
			"contexts":    infos,
		})
		return 0
	}
	if len(infos) == 0 {
		fmt.Println("No contexts configured.")
		return 0
	}
	fmt.Printf("  %-14s %-8s %-38s %s\n", "NAME", "STATUS", "REPO", "DESCRIPTION")
	for _, c := range infos {
		mark := " "
		if c.Active {
			mark = "*"
		}
		status := "missing"
		if c.Exists {
			status = "ok"
		}
		fmt.Printf("%s %-14s %-8s %-38s %s\n", mark, c.Name, status, c.Repo, c.Description)
	}
	return 0
}

func cmdCtxAdd(args []string) int {
	var pos []string
	var desc string
	var useNow bool
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--use" || a == "-use":
			useNow = true
		case a == "--description" || a == "-description" || a == "-d":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "liv ctx add: missing value for --description")
				return 2
			}
			i++
			desc = args[i]
		case strings.HasPrefix(a, "--description="):
			desc = strings.TrimPrefix(a, "--description=")
		case strings.HasPrefix(a, "-d="):
			desc = strings.TrimPrefix(a, "-d=")
		case strings.HasPrefix(a, "-"):
			fmt.Fprintf(os.Stderr, "liv ctx add: unknown flag %q\n", a)
			return 2
		default:
			pos = append(pos, a)
		}
	}
	if len(pos) != 2 {
		fmt.Fprintln(os.Stderr, "usage: liv ctx add <name> <repo-path> [--description \"...\"] [--use]")
		return 2
	}
	name := strings.TrimSpace(pos[0])
	repoPath := strings.TrimSpace(pos[1])
	if err := model.ValidateContextName(name); err != nil {
		fmt.Fprintln(os.Stderr, "liv ctx add:", err)
		return 2
	}
	cfg, _, err := model.LoadContexts()
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv ctx add:", err)
		return 1
	}
	cfg.Contexts[name] = &model.ContextEntry{
		Name:        name,
		Repo:        repoPath,
		Description: strings.TrimSpace(desc),
	}
	if useNow {
		cfg.Current = name
	}
	if err := model.SaveContexts(cfg); err != nil {
		fmt.Fprintln(os.Stderr, "liv ctx add:", err)
		return 1
	}
	abs := model.ResolveContextPath(repoPath)
	fmt.Printf("Saved context %s -> %s\n", name, abs)
	if useNow {
		fmt.Printf("Active context set to %s\n", name)
	}
	if _, err := os.Stat(abs + "/inventory.toml"); err != nil {
		fmt.Fprintf(os.Stderr, "warning: %s/inventory.toml does not exist yet\n", abs)
	}
	return 0
}

// --- Upstream Sources (`liv source`) ------------------------------------------------------------

func cmdSource(args []string) int {
	sub := "list"
	rest := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub = args[0]
		rest = args[1:]
	}
	switch sub {
	case "-h", "--help", "help":
		fmt.Print(`usage: liv source [list|sync|promote]

Commands:
  liv source [list] [--json]                              list [sources.*] mounted from inventory.toml
  liv source sync [--json]                                clone or fast-forward pull remote [sources.*] into local cache
  liv source promote <src> <cat:item> [--branch] [--push] promote a local item onto a clean feature branch in an upstream source
`)
		return 0
	case "list", "ls":
		fs := flag.NewFlagSet("source list", flag.ContinueOnError)
		asJSON := fs.Bool("json", false, "output JSON")
		repoFlag := fs.String("repo", "", "path to livery repo")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		root, err := mustRepoRoot(*repoFlag)
		if err != nil {
			fmt.Fprintln(os.Stderr, "liv:", err)
			return 1
		}
		repo, err := model.LoadRepo(root)
		if err != nil {
			fmt.Fprintln(os.Stderr, "liv:", err)
			return 1
		}
		if *asJSON {
			srcs := repo.Sources
			if srcs == nil {
				srcs = []*model.MountedSource{}
			}
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(map[string]any{
				"sources":  srcs,
				"warnings": repo.SourceWarnings,
			})
			return 0
		}
		if len(repo.Sources) == 0 {
			fmt.Println("No [sources.*] configured in inventory.toml.")
			return 0
		}
		fmt.Printf("%-14s %-6s %-10s %-10s %s\n", "NAME", "KIND", "STATUS", "COMMIT", "REPO")
		for _, s := range repo.Sources {
			st := "missing"
			if s.Available {
				st = "ready"
			}
			commit := s.Commit
			if commit == "" {
				commit = "-"
			}
			fmt.Printf("%-14s %-6s %-10s %-10s %s\n", s.Spec.Name, s.Kind, st, commit, s.Spec.Repo)
			if len(s.Locked) > 0 {
				fmt.Printf("  locked: %s\n", strings.Join(s.Locked, ", "))
			}
			if s.Warning != "" {
				fmt.Printf("  warn  : %s\n", s.Warning)
			}
		}
		return 0

	case "sync":
		fs := flag.NewFlagSet("source sync", flag.ContinueOnError)
		asJSON := fs.Bool("json", false, "output JSON")
		repoFlag := fs.String("repo", "", "path to livery repo")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		root, err := mustRepoRoot(*repoFlag)
		if err != nil {
			fmt.Fprintln(os.Stderr, "liv:", err)
			return 1
		}
		repo, err := model.LoadRepo(root)
		if err != nil {
			fmt.Fprintln(os.Stderr, "liv:", err)
			return 1
		}
		results := fleet.SyncSources(repo)
		allOK := true
		for _, r := range results {
			if !r.OK {
				allOK = false
			}
		}
		if *asJSON {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(map[string]any{"ok": allOK, "results": results})
		} else if len(results) == 0 {
			fmt.Println("No [sources.*] configured in inventory.toml.")
		} else {
			for _, r := range results {
				if r.OK {
					fmt.Printf("  [ok ] %-14s %-10s %s (%s)\n", r.Name, r.Status, r.Commit, r.LocalPath)
				} else {
					fmt.Fprintf(os.Stderr, "  [err] %-14s %s\n", r.Name, r.Error)
				}
			}
		}
		if !allOK {
			return 1
		}
		return 0

	case "promote":
		return cmdSourcePromote(rest)

	default:
		fmt.Fprintf(os.Stderr, "liv source: unknown subcommand %q (expected list, sync, promote)\n", sub)
		return 2
	}
}

// --- Promote-to-Upstream (`liv source promote`) -------------------------------------------------

func cmdSourcePromote(args []string) int {
	var pos []string
	var branchName string
	var repoFlag string
	var push bool
	var asJSON bool

	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-h" || a == "--help":
			fmt.Print(`usage: liv source promote <source> <category:name> [--branch <branch>] [--push] [--json] [--repo <dir>]

Promote a local skill, MCP server, hook, plugin, agent, extra, fragment, profile, or launcher
onto a clean feature branch in a mounted upstream source repository.

Examples:
  liv source promote team skill:my-tool
  liv source promote team fragment:style/concise --branch feat/style-concise
  liv source promote team mcp:github --push
`)
			return 0
		case a == "--push" || a == "-push":
			push = true
		case a == "--json" || a == "-json":
			asJSON = true
		case a == "--branch" || a == "-branch" || a == "-b":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "liv source promote: missing value for --branch")
				return 2
			}
			i++
			branchName = args[i]
		case strings.HasPrefix(a, "--branch="):
			branchName = strings.TrimPrefix(a, "--branch=")
		case a == "--repo" || a == "-repo":
			if i+1 >= len(args) {
				fmt.Fprintln(os.Stderr, "liv source promote: missing value for --repo")
				return 2
			}
			i++
			repoFlag = args[i]
		case strings.HasPrefix(a, "--repo="):
			repoFlag = strings.TrimPrefix(a, "--repo=")
		case strings.HasPrefix(a, "-"):
			fmt.Fprintf(os.Stderr, "liv source promote: unknown flag %q\n", a)
			return 2
		default:
			pos = append(pos, a)
		}
	}

	if len(pos) != 2 {
		fmt.Fprintln(os.Stderr, "usage: liv source promote <source> <category:name> [--branch <br>] [--push]")
		return 2
	}
	sourceName := strings.TrimSpace(pos[0])
	cat, itemName, err := fleet.ParsePromoteItemRef(pos[1])
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv source promote:", err)
		return 2
	}

	root, err := mustRepoRoot(repoFlag)
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv:", err)
		return 1
	}
	repo, err := model.LoadRepo(root)
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv:", err)
		return 1
	}
	res, err := fleet.PromoteToSource(repo, sourceName, cat, itemName, branchName, push)
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv source promote:", err)
		return 1
	}
	if asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(res)
		return 0
	}
	fmt.Println(res.Message)
	fmt.Printf("  repo   : %s\n", res.RepoPath)
	fmt.Printf("  branch : %s (base: %s, commit: %s)\n", res.Branch, res.BaseBranch, res.Commit)
	fmt.Printf("  files  : %s\n", strings.Join(res.Files, ", "))
	if res.Pushed {
		fmt.Printf("  pushed : origin/%s\n", res.Branch)
	}
	for _, step := range res.NextSteps {
		fmt.Printf("  next   : %s\n", step)
	}
	return 0
}
