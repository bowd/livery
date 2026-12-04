package cli

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/bowd/livery/internal/fleet"
	"github.com/bowd/livery/internal/model"
	"github.com/bowd/livery/internal/remote"
	"github.com/bowd/livery/internal/skillshare"
)

// --- Environment Management (`liv env`) ---------------------------------------------------------

func printEnvUsage() {
	fmt.Print(`usage: liv env [ls|show|edit|discover|probe|add|rm|bootstrap]

Commands:
  liv env [ls] [--json]                             list configured environments in inventory.toml
  liv env show <id> [--json]                        show full configuration and assigned counts for an environment
  liv env edit <id> [flags]                         edit environment settings in inventory.toml (run with --help for flags)
  liv env discover [--json]                         discover local, Herdr, Tailscale & ~/.ssh/config hosts
  liv env probe <ssh-or-local> [--json]             probe OS/arch, liv, skillshare & harnesses on a host
  liv env add <ssh-or-local> [--id] [--profiles] [--targets] [--no-probe]
                                                    probe and add an environment to inventory.toml
  liv env rm <id>                                   remove an environment from inventory.toml
  liv env bootstrap <id|--all> [--skillshare] [--harnesses]
                                                    cross-compile & install liv onto remote environment(s)
`)
}

func printEnvEditUsage() {
	fmt.Print(`usage: liv env edit <id> [options]

Options:
  --ssh <local|user@host>                    update SSH target
  --profiles <p1,p2|none>                    replace profile list
  --add-profile <p1,p2>                      add profile(s) to this environment
  --rm-profile <p1,p2>                       remove profile(s) from this environment
  --providers <claude,codex>                 prompt providers compiled on this host
  --targets <claude,codex,opencode,...>      harness skillshare targets (syncs env-overrides)
  --mode <merge|symlink|copy>                skillshare sync mode (syncs env-overrides)
  --roles <r1,r2|none>                       environment role tags
  --external <pat1,pat2|none>                host-specific external item patterns
  --git-remote <url|none|inherit>            skillshare git remote ('none' opts out, 'inherit' uses [defaults])
  --branch-prefix <prefix|inherit>           skillshare git branch prefix (default: env/)
  --default-launcher <h=id,...|none|inherit> herdr_default_launchers (e.g. claude=claude-gateway,codex=codex-gateway)
  --install-harnesses <true|false>           auto-install configured harnesses on bootstrap
  --emit-shims <true|false>                  install ~/.local/bin launcher shims
  --sync-identity-hooks <true|false>         wire Livery identity & dynamic role/agent doc hooks
  --sync-herdr-programs <true|false>         sync Herdr programs.json
  --sync-herdr-templates <true|false>        sync Herdr templates/*.md
  --sync-t3-providers <true|false>           sync T3 Code provider instances
  --json                                     output updated summary as JSON
  --repo <dir>                               path to livery repo
`)
}

// reorderFlagsFirst allows positional arguments (like <id> or <ssh>) to appear before flags
// with Go's standard flag.FlagSet.
func reorderFlagsFirst(args []string, boolFlags map[string]bool) []string {
	var flagsOut, posOut []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			posOut = append(posOut, args[i+1:]...)
			break
		}
		if strings.HasPrefix(a, "-") && a != "-" {
			flagsOut = append(flagsOut, a)
			name := strings.TrimLeft(a, "-")
			if strings.Contains(name, "=") || boolFlags[name] {
				continue
			}
			if i+1 < len(args) {
				i++
				flagsOut = append(flagsOut, args[i])
			}
			continue
		}
		posOut = append(posOut, a)
	}
	return append(flagsOut, posOut...)
}

func effectiveEnvHarnesses(root string, t *model.Target) ([]string, string) {
	ov := skillshare.LoadEnvOverride(root, t)
	var harnesses []string
	for k := range ov.Targets {
		harnesses = append(harnesses, k)
	}
	sort.Strings(harnesses)
	if len(harnesses) == 0 {
		harnesses = t.EffectiveSkillshareTargets()
	}
	mode := ov.Mode
	if mode == "" {
		mode = t.SkillshareMode
	}
	if mode == "" {
		mode = "merge"
	}
	return harnesses, mode
}

func cmdEnv(args []string) int {
	sub := "ls"
	rest := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub = args[0]
		rest = args[1:]
	} else if len(args) > 0 && (args[0] == "-h" || args[0] == "--help") {
		sub = "help"
	}

	switch sub {
	case "-h", "--help", "help":
		printEnvUsage()
		return 0
	case "ls", "list":
		return cmdEnvList(rest)
	case "show":
		return cmdEnvShow(rest)
	case "edit":
		return cmdEnvEdit(rest)
	case "discover":
		fs := flag.NewFlagSet("env discover", flag.ContinueOnError)
		asJSON := fs.Bool("json", false, "output JSON")
		repoFlag := fs.String("repo", "", "path to livery repo")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		var repo *model.Repo
		if root, err := mustRepoRoot(*repoFlag); err == nil {
			repo, _ = model.LoadRepo(root)
		}
		hosts := fleet.DiscoverEnvironments(repo)
		if *asJSON {
			writeCLIJSON(hosts)
			return 0
		}
		fmt.Printf("%-26s %-10s %-18s %s\n", "SSH", "STATE", "SOURCES", "STATUS")
		for _, h := range hosts {
			st := "offline"
			if h.Online {
				st = "online"
			}
			cfg := "unconfigured"
			if h.Configured {
				cfg = "configured"
			}
			fmt.Printf("%-26s %-10s %-18s %s\n", h.SSH, st, strings.Join(h.Sources, ","), cfg)
		}
		return 0

	case "probe":
		fs := flag.NewFlagSet("env probe", flag.ContinueOnError)
		asJSON := fs.Bool("json", false, "output JSON")
		repoFlag := fs.String("repo", "", "path to livery repo")
		norm := reorderFlagsFirst(rest, map[string]bool{"json": true})
		if err := fs.Parse(norm); err != nil || fs.NArg() != 1 {
			fmt.Fprintln(os.Stderr, "usage: liv env probe <ssh-or-local> [--json]")
			return 2
		}
		sshTarget := fs.Arg(0)
		var repo *model.Repo
		if root, err := mustRepoRoot(*repoFlag); err == nil {
			repo, _ = model.LoadRepo(root)
		}
		if repo == nil {
			repo = &model.Repo{Profiles: map[string]*model.Profile{}}
		}
		spec, pr := fleet.SuggestTargetFromProbe(repo, sshTarget, "")
		if *asJSON {
			writeCLIJSON(map[string]any{"probe": pr, "suggested": spec})
			return 0
		}
		if !pr.OK {
			fmt.Fprintf(os.Stderr, "probe %s failed: %s\n", sshTarget, pr.Error)
			return 1
		}
		fmt.Printf("Host:       %s (%s/%s, nixos=%v)\n", sshTarget, pr.OS, pr.Arch, pr.IsNixOS)
		fmt.Printf("liv:        installed=%v (%s)\n", pr.LivInstalled, pr.LivVersion)
		fmt.Printf("skillshare: installed=%v (%s)\n", pr.Installed, pr.Version)
		fmt.Printf("harnesses:  %s\n", strings.Join(pr.Harnesses, ", "))
		fmt.Printf("skills:     %s\n", strings.Join(pr.ExistingSkills, ", "))
		fmt.Printf("suggested:  id=%s profiles=%v targets=%v\n", spec.ID, spec.Profiles, spec.SkillshareTargets)
		return 0

	case "add":
		fs := flag.NewFlagSet("env add", flag.ContinueOnError)
		id := fs.String("id", "", "environment id (defaults to ssh target)")
		profilesFlag := fs.String("profiles", "", "comma-separated profiles")
		targetsFlag := fs.String("targets", "", "comma-separated skillshare targets")
		noProbe := fs.Bool("no-probe", false, "skip live SSH probe")
		repoFlag := fs.String("repo", "", "path to livery repo")
		norm := reorderFlagsFirst(rest, map[string]bool{"no-probe": true})
		if err := fs.Parse(norm); err != nil || fs.NArg() != 1 {
			fmt.Fprintln(os.Stderr, "usage: liv env add <ssh-or-local> [--id <id>] [--profiles base] [--targets claude,codex] [--no-probe]")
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
		sshTarget := fs.Arg(0)
		var spec model.NewTargetSpec
		if !*noProbe {
			var pr remote.HostProbe
			spec, pr = fleet.SuggestTargetFromProbe(repo, sshTarget, *id)
			if !pr.OK {
				fmt.Fprintf(os.Stderr, "warning: SSH probe failed (%s); using defaults\n", pr.Error)
			}
		} else {
			spec = model.NewTargetSpec{
				ID:                *id,
				SSH:               sshTarget,
				Providers:         []string{"claude", "codex"},
				Profiles:          []string{"base"},
				SkillshareTargets: []string{"claude", "codex"},
			}
		}
		if *id != "" {
			spec.ID = *id
		}
		if spec.ID == "" {
			spec.ID = sshTarget
		}
		if *profilesFlag != "" {
			spec.Profiles = splitCSV(*profilesFlag)
		}
		if *targetsFlag != "" {
			spec.SkillshareTargets = splitCSV(*targetsFlag)
		}
		if err := model.AddTargetToInventory(root, spec); err != nil {
			fmt.Fprintln(os.Stderr, "liv env add:", err)
			return 1
		}
		if repo2, err := model.LoadRepo(root); err == nil {
			if t, err := repo2.Target(spec.ID); err == nil {
				_ = skillshare.SaveEnvOverride(root, t.ID, skillshare.LoadEnvOverride(root, t))
			}
		}
		fmt.Printf("Added %s (%s) to %s\n", spec.ID, spec.SSH, filepath.Join(root, "inventory.toml"))
		fmt.Printf("Next: liv env bootstrap %s --skillshare && liv plan --target %s && liv sync --target %s\n", spec.ID, spec.ID, spec.ID)
		return 0

	case "rm", "remove":
		fs := flag.NewFlagSet("env rm", flag.ContinueOnError)
		repoFlag := fs.String("repo", "", "path to livery repo")
		norm := reorderFlagsFirst(rest, map[string]bool{})
		if err := fs.Parse(norm); err != nil || fs.NArg() != 1 {
			fmt.Fprintln(os.Stderr, "usage: liv env rm <target-id>")
			return 2
		}
		root, err := mustRepoRoot(*repoFlag)
		if err != nil {
			fmt.Fprintln(os.Stderr, "liv:", err)
			return 1
		}
		if err := model.RemoveTargetFromInventory(root, fs.Arg(0)); err != nil {
			fmt.Fprintln(os.Stderr, "liv env rm:", err)
			return 1
		}
		fmt.Printf("Removed %s from inventory.toml\n", fs.Arg(0))
		return 0

	case "bootstrap":
		fs := flag.NewFlagSet("env bootstrap", flag.ContinueOnError)
		withSS := fs.Bool("skillshare", false, "also install stock skillshare binary")
		withHarnesses := fs.Bool("harnesses", false, "also install configured harness CLIs (claude, codex, agy, opencode)")
		allFlag := fs.Bool("all", false, "bootstrap all remote targets")
		repoFlag := fs.String("repo", "", "path to livery repo")
		norm := reorderFlagsFirst(rest, map[string]bool{"skillshare": true, "harnesses": true, "all": true})
		if err := fs.Parse(norm); err != nil || (!*allFlag && fs.NArg() != 1) {
			fmt.Fprintln(os.Stderr, "usage: liv env bootstrap <target-id|--all> [--skillshare] [--harnesses]")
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
		var targets []*model.Target
		if *allFlag {
			for _, t := range repo.Targets {
				if !t.IsLocal() {
					targets = append(targets, t)
				}
			}
		} else {
			t, err := repo.Target(fs.Arg(0))
			if err != nil {
				fmt.Fprintln(os.Stderr, "liv:", err)
				return 2
			}
			targets = []*model.Target{t}
		}
		rc := 0
		for _, t := range targets {
			res, err := remote.BootstrapLiv(root, t)
			if err != nil {
				fmt.Fprintf(os.Stderr, "liv env bootstrap %s: %v\n", t.ID, err)
				rc = 1
				continue
			}
			fmt.Printf("Installed %v (%v/%v) on %s -> %v\n", res["version"], res["os"], res["arch"], t.ID, res["bin"])
			if *withSS {
				ssRes := remote.InstallSkillshare(t, "auto")
				if ok, _ := ssRes["ok"].(bool); ok {
					fmt.Printf("Installed skillshare %v on %s -> %v\n", ssRes["version"], t.ID, ssRes["bin"])
				} else {
					fmt.Fprintf(os.Stderr, "skillshare install failed on %s: %v\n", t.ID, ssRes["error"])
					rc = 1
				}
			}
			if *withHarnesses || t.InstallHarnesses {
				hrs, herr := remote.EnsureHarnesses(t, fleet.TargetHarnesses(repo, t), false)
				for _, hr := range hrs {
					if hr.OK {
						fmt.Printf("Harness %-8s [%s] on %s -> %s (%s)\n", hr.Harness, hr.Status, t.ID, hr.Bin, hr.Version)
					}
				}
				if herr != nil {
					fmt.Fprintf(os.Stderr, "harness install failed on %s: %v\n", t.ID, herr)
					rc = 1
				}
			}
		}
		return rc

	default:
		fmt.Fprintf(os.Stderr, "liv env: unknown subcommand %q (expected ls, show, edit, discover, probe, add, rm, bootstrap)\n", sub)
		return 2
	}
}

func cmdEnvList(args []string) int {
	fs := flag.NewFlagSet("env ls", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "output JSON")
	repoFlag := fs.String("repo", "", "path to livery repo")
	if err := fs.Parse(args); err != nil {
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

	type envRow struct {
		ID           string   `json:"id"`
		SSH          string   `json:"ssh"`
		IsLocal      bool     `json:"is_local"`
		Profiles     []string `json:"profiles"`
		Harnesses    []string `json:"harnesses"`
		Mode         string   `json:"mode"`
		GitRemote    string   `json:"skillshare_git_remote,omitempty"`
		GitBranch    string   `json:"skillshare_branch,omitempty"`
		AutoInstall  bool     `json:"install_harnesses"`
	}

	rows := make([]envRow, 0, len(repo.Targets))
	for _, t := range repo.Targets {
		harnesses, mode := effectiveEnvHarnesses(root, t)
		profs := t.Profiles
		if profs == nil {
			profs = []string{}
		}
		if harnesses == nil {
			harnesses = []string{}
		}
		branch := ""
		if t.SkillshareGitRemote != "" {
			branch = t.SkillshareBranch()
		}
		rows = append(rows, envRow{
			ID:          t.ID,
			SSH:         t.SSH,
			IsLocal:     t.IsLocal(),
			Profiles:    profs,
			Harnesses:   harnesses,
			Mode:        mode,
			GitRemote:   t.SkillshareGitRemote,
			GitBranch:   branch,
			AutoInstall: t.InstallHarnesses,
		})
	}

	if *asJSON {
		writeCLIJSON(rows)
		return 0
	}
	if len(rows) == 0 {
		fmt.Println("No environments configured in inventory.toml (run `liv env discover` or `liv env add`).")
		return 0
	}
	fmt.Printf("%-24s %-22s %-28s %-24s %s\n", "ID", "SSH", "PROFILES", "HARNESSES", "GIT BRANCH")
	for _, r := range rows {
		profs := strings.Join(r.Profiles, ", ")
		if profs == "" {
			profs = "-"
		}
		harns := strings.Join(r.Harnesses, ", ")
		if len(harns) > 22 {
			harns = harns[:19] + "..."
		}
		gitCol := "-"
		if r.GitBranch != "" {
			gitCol = r.GitBranch
		}
		fmt.Printf("%-24s %-22s %-28s %-24s %s\n", r.ID, r.SSH, profs, harns, gitCol)
	}
	return 0
}

func cmdEnvShow(args []string) int {
	fs := flag.NewFlagSet("env show", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "output JSON")
	repoFlag := fs.String("repo", "", "path to livery repo")
	norm := reorderFlagsFirst(args, map[string]bool{"json": true})
	if err := fs.Parse(norm); err != nil || fs.NArg() != 1 {
		fmt.Fprintln(os.Stderr, "usage: liv env show <target-id> [--json]")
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
	t, err := repo.Target(fs.Arg(0))
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv env show:", err)
		return 2
	}

	harnesses, mode := effectiveEnvHarnesses(root, t)
	rawFields, _ := model.RawTargetFields(root, t.ID)
	ownExt, defExt := model.TargetOwnExternal(root, t.ID)
	_, gitExplicit := rawFields["skillshare_git_remote"]
	_, launchersExplicit := rawFields["herdr_default_launchers"]

	skills, _ := repo.ResolveHostCategoryItems(t, "skills")
	mcps, _ := repo.ResolveHostCategoryItems(t, "mcp")
	hooks, _ := repo.ResolveHostCategoryItems(t, "hooks")
	prompts, _ := repo.ResolveHostCategoryItems(t, "prompts")
	launchers, _ := repo.ResolveHostCategoryItems(t, "launchers")

	doc := map[string]any{
		"id":                       t.ID,
		"ssh":                      t.SSH,
		"is_local":                 t.IsLocal(),
		"providers":                t.Providers,
		"profiles":                 t.Profiles,
		"harnesses":                harnesses,
		"skillshare_mode":          mode,
		"roles":                    t.Roles,
		"external":                 ownExt,
		"defaults_external":        defExt,
		"skillshare_git_remote":    t.SkillshareGitRemote,
		"skillshare_git_explicit":  gitExplicit,
		"skillshare_branch":        t.SkillshareBranch(),
		"skillshare_branch_prefix": t.SkillshareBranchPrefix,
		"herdr_default_launchers":  t.HerdrDefaultLaunchers,
		"herdr_launchers_explicit": launchersExplicit,
		"install_harnesses":        t.InstallHarnesses,
		"emit_shims":               t.EmitShims,
		"sync_identity_hooks":      t.SyncIdentityHooks,
		"sync_herdr_programs":      t.SyncHerdrPrograms,
		"sync_herdr_templates":     t.SyncHerdrTemplates,
		"sync_t3_providers":        t.SyncT3Providers,
		"assigned": map[string]int{
			"skills":    len(skills),
			"mcp":       len(mcps),
			"hooks":     len(hooks),
			"prompts":   len(prompts),
			"launchers": len(launchers),
		},
	}

	if *asJSON {
		writeCLIJSON(doc)
		return 0
	}

	fmt.Printf("id                   : %s\n", t.ID)
	fmt.Printf("ssh                  : %s\n", t.SSH)
	fmt.Printf("providers            : %s\n", joinOrDash(t.Providers))
	fmt.Printf("profiles             : %s\n", joinOrDash(t.Profiles))
	fmt.Printf("harnesses            : %s (mode: %s)\n", joinOrDash(harnesses), mode)
	if len(t.Roles) > 0 {
		fmt.Printf("roles                : %s\n", strings.Join(t.Roles, ", "))
	}
	if len(ownExt) > 0 || len(defExt) > 0 {
		fmt.Printf("external             : %s", joinOrDash(ownExt))
		if len(defExt) > 0 {
			fmt.Printf(" (+%d from defaults)", len(defExt))
		}
		fmt.Println()
	}
	gitNote := "(disabled)"
	if t.SkillshareGitRemote != "" {
		src := "inherited"
		if gitExplicit {
			src = "explicit"
		}
		gitNote = fmt.Sprintf("%s -> %s (%s)", t.SkillshareGitRemote, t.SkillshareBranch(), src)
	} else if gitExplicit {
		gitNote = "(disabled / opted out)"
	}
	fmt.Printf("skillshare git       : %s\n", gitNote)
	if len(t.HerdrDefaultLaunchers) > 0 {
		var pairs []string
		keys := make([]string, 0, len(t.HerdrDefaultLaunchers))
		for k := range t.HerdrDefaultLaunchers {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			pairs = append(pairs, fmt.Sprintf("%s=%s", k, t.HerdrDefaultLaunchers[k]))
		}
		src := "inherited"
		if launchersExplicit {
			src = "explicit"
		}
		fmt.Printf("default launchers    : %s (%s)\n", strings.Join(pairs, ", "), src)
	}
	fmt.Printf("integrations         : identity_hooks=%v  install_harnesses=%v  herdr_programs=%v  herdr_templates=%v  t3=%v  shims=%v\n",
		t.SyncIdentityHooks, t.InstallHarnesses, t.SyncHerdrPrograms, t.SyncHerdrTemplates, t.SyncT3Providers, t.EmitShims)
	fmt.Printf("assigned             : %d skills, %d mcp, %d hooks, %d prompts, %d launchers\n",
		len(skills), len(mcps), len(hooks), len(prompts), len(launchers))
	return 0
}

func cmdEnvEdit(args []string) int {
	for _, a := range args {
		if a == "-h" || a == "--help" || a == "help" {
			printEnvEditUsage()
			return 0
		}
	}

	var pos []string
	var repoFlag string
	var asJSON bool
	patch := map[string]any{}
	var addProfiles, rmProfiles []string
	var newTargets []string
	targetsSet := false
	var newMode string

	nextVal := func(i *int, flagName string) (string, bool) {
		if *i+1 >= len(args) {
			fmt.Fprintf(os.Stderr, "liv env edit: missing value for %s\n", flagName)
			return "", false
		}
		*i++
		return args[*i], true
	}

	parseBoolVal := func(flagName, raw string) (bool, bool) {
		b, err := strconv.ParseBool(strings.TrimSpace(raw))
		if err != nil {
			fmt.Fprintf(os.Stderr, "liv env edit: %s expects true or false, got %q\n", flagName, raw)
			return false, false
		}
		return b, true
	}

	parseListOrNone := func(raw string) []string {
		tr := strings.TrimSpace(raw)
		if tr == "" || strings.EqualFold(tr, "none") {
			return []string{}
		}
		return splitCSV(tr)
	}

	for i := 0; i < len(args); i++ {
		a := args[i]
		if !strings.HasPrefix(a, "-") || a == "-" {
			pos = append(pos, a)
			continue
		}
		name, eqVal, hasEq := strings.Cut(strings.TrimLeft(a, "-"), "=")
		getVal := func() (string, bool) {
			if hasEq {
				return eqVal, true
			}
			return nextVal(&i, "--"+name)
		}

		switch name {
		case "json":
			asJSON = true
		case "repo":
			v, ok := getVal()
			if !ok {
				return 2
			}
			repoFlag = v
		case "ssh":
			v, ok := getVal()
			if !ok {
				return 2
			}
			patch["ssh"] = strings.TrimSpace(v)
		case "profiles":
			v, ok := getVal()
			if !ok {
				return 2
			}
			patch["profiles"] = parseListOrNone(v)
		case "add-profile":
			v, ok := getVal()
			if !ok {
				return 2
			}
			addProfiles = append(addProfiles, splitCSV(v)...)
		case "rm-profile":
			v, ok := getVal()
			if !ok {
				return 2
			}
			rmProfiles = append(rmProfiles, splitCSV(v)...)
		case "providers":
			v, ok := getVal()
			if !ok {
				return 2
			}
			patch["providers"] = splitCSV(v)
		case "targets":
			v, ok := getVal()
			if !ok {
				return 2
			}
			newTargets = parseListOrNone(v)
			targetsSet = true
			patch["skillshare_targets"] = newTargets
		case "mode":
			v, ok := getVal()
			if !ok {
				return 2
			}
			newMode = strings.TrimSpace(v)
			patch["skillshare_mode"] = newMode
		case "roles":
			v, ok := getVal()
			if !ok {
				return 2
			}
			patch["roles"] = parseListOrNone(v)
		case "external":
			v, ok := getVal()
			if !ok {
				return 2
			}
			patch["external"] = parseListOrNone(v)
		case "git-remote":
			v, ok := getVal()
			if !ok {
				return 2
			}
			tr := strings.TrimSpace(v)
			switch strings.ToLower(tr) {
			case "inherit":
				patch["skillshare_git_remote"] = nil
			case "none", "off", "false":
				patch["skillshare_git_remote"] = ""
			default:
				patch["skillshare_git_remote"] = tr
			}
		case "branch-prefix":
			v, ok := getVal()
			if !ok {
				return 2
			}
			tr := strings.TrimSpace(v)
			if strings.EqualFold(tr, "inherit") || tr == "" {
				patch["skillshare_branch_prefix"] = nil
			} else {
				patch["skillshare_branch_prefix"] = tr
			}
		case "default-launcher":
			v, ok := getVal()
			if !ok {
				return 2
			}
			tr := strings.TrimSpace(v)
			if strings.EqualFold(tr, "inherit") {
				patch["herdr_default_launchers"] = nil
			} else if strings.EqualFold(tr, "none") {
				patch["herdr_default_launchers"] = map[string]string{}
			} else {
				cur, _ := patch["herdr_default_launchers"].(map[string]string)
				if cur == nil {
					cur = map[string]string{}
				}
				for _, item := range splitCSV(tr) {
					hk, hv, hasSep := strings.Cut(item, "=")
					hk, hv = strings.TrimSpace(hk), strings.TrimSpace(hv)
					if !hasSep || hk == "" || hv == "" {
						fmt.Fprintf(os.Stderr, "liv env edit: --default-launcher expects harness=launcher-id (got %q)\n", item)
						return 2
					}
					cur[hk] = hv
				}
				patch["herdr_default_launchers"] = cur
			}
		case "install-harnesses", "emit-shims", "sync-identity-hooks", "sync-herdr-programs", "sync-herdr-templates", "sync-t3-providers":
			v, ok := getVal()
			if !ok {
				return 2
			}
			b, ok := parseBoolVal("--"+name, v)
			if !ok {
				return 2
			}
			patch[strings.ReplaceAll(name, "-", "_")] = b
		default:
			fmt.Fprintf(os.Stderr, "liv env edit: unknown flag %q (run `liv env edit --help`)\n", a)
			return 2
		}
	}

	if len(pos) != 1 {
		fmt.Fprintln(os.Stderr, "usage: liv env edit <target-id> [options] (run `liv env edit --help`)")
		return 2
	}
	targetID := pos[0]

	if len(patch) == 0 && len(addProfiles) == 0 && len(rmProfiles) == 0 {
		fmt.Fprintln(os.Stderr, "liv env edit: no changes specified (run `liv env edit --help`)")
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
	t, err := repo.Target(targetID)
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv env edit:", err)
		return 2
	}

	// Merge --add-profile / --rm-profile against current (or explicitly replaced) profile list.
	if len(addProfiles) > 0 || len(rmProfiles) > 0 {
		baseProfs := append([]string(nil), t.Profiles...)
		if explicit, ok := patch["profiles"].([]string); ok {
			baseProfs = append([]string(nil), explicit...)
		}
		rmSet := map[string]bool{}
		for _, p := range rmProfiles {
			rmSet[p] = true
		}
		var merged []string
		seen := map[string]bool{}
		for _, p := range baseProfs {
			if !rmSet[p] && !seen[p] {
				seen[p] = true
				merged = append(merged, p)
			}
		}
		for _, p := range addProfiles {
			if !rmSet[p] && !seen[p] {
				seen[p] = true
				merged = append(merged, p)
			}
		}
		patch["profiles"] = merged
	}

	changed, err := model.UpdateTargetInInventory(root, targetID, patch)
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv env edit:", err)
		return 1
	}

	// Keep env-overrides/<id>.yaml in lockstep when --targets or --mode is updated!
	if targetsSet || newMode != "" {
		repo2, err := model.LoadRepo(root)
		if err == nil {
			if t2, err := repo2.Target(targetID); err == nil {
				ov := skillshare.LoadEnvOverride(root, t2)
				if newMode != "" {
					ov.Mode = newMode
				}
				if targetsSet {
					nextMap := map[string]any{}
					for _, tn := range newTargets {
						if prev, ok := ov.Targets[tn]; ok {
							nextMap[tn] = prev
						} else if tn == "codex" {
							cp := t2.ProviderSkillDirs["codex"]
							if cp == "" {
								cp = "~/.codex/skills"
							}
							nextMap[tn] = map[string]any{"skills": map[string]any{"path": cp}}
						} else {
							nextMap[tn] = map[string]any{}
						}
					}
					ov.Targets = nextMap
				}
				if err := skillshare.SaveEnvOverride(root, targetID, ov); err != nil {
					fmt.Fprintln(os.Stderr, "liv env edit (env-overrides):", err)
					return 1
				}
			}
		}
	}

	if asJSON {
		writeCLIJSON(map[string]any{"ok": true, "id": targetID, "changed": changed})
		return 0
	}
	fmt.Printf("Updated %s (%s)\n", targetID, strings.Join(changed, ", "))
	fmt.Printf("Next: liv plan --target %s && liv sync --target %s\n", targetID, targetID)
	return 0
}

func joinOrDash(list []string) string {
	if len(list) == 0 {
		return "-"
	}
	return strings.Join(list, ", ")
}
