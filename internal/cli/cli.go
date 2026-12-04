package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/bowd/livery/internal/fleet"
	"github.com/bowd/livery/internal/herdr"
	"github.com/bowd/livery/internal/identity"
	"github.com/bowd/livery/internal/launcher"
	"github.com/bowd/livery/internal/model"
	"github.com/bowd/livery/internal/remote"
	"github.com/bowd/livery/internal/render"
	"github.com/bowd/livery/internal/secrets"
	"github.com/bowd/livery/internal/skillshare"
	"github.com/bowd/livery/internal/ui"
	"github.com/bowd/livery/internal/version"
)

var cliContextOverride string

func Run(args []string) int {
	ctxName, rem, err := extractGlobalContext(args)
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv:", err)
		return 2
	}
	prevCtx := cliContextOverride
	cliContextOverride = ctxName
	defer func() { cliContextOverride = prevCtx }()

	if len(rem) == 0 {
		if ctxName != "" {
			fmt.Fprintln(os.Stderr, "liv: command required after -c/--context (run `liv --help`)")
			return 2
		}
		printUsage()
		return 0
	}
	cmd := rem[0]
	rest := rem[1:]

	// Direct harness launch: `liv <claude|codex|opencode|openclaw|agy> <profile> [args...]`
	// Accept `antigravity` as an alias for `agy`. Zero flag parsing after <profile>: every trailing argument is passed verbatim!
	if cmd == "antigravity" {
		cmd = "agy"
	}
	if _, isHarness := launcher.Drivers[cmd]; isHarness {
		return cmdHarnessLaunch(cmd, rest)
	}

	switch cmd {
	case "-h", "--help", "help":
		printUsage()
		return 0
	case "version", "--version", "-v":
		fmt.Printf("liv %s (%s %s)\n", version.Version, version.Commit, version.Date)
		return 0
	case "_remote":
		return remote.RunAgentStdio()
	case "hook":
		return cmdHook(rest)
	case "id":
		return cmdID(rest)
	case "ctx", "context":
		return cmdCtx(rest)
	case "source", "sources":
		return cmdSource(rest)
	case "promote":
		return cmdPromote(rest)
	case "run":
		return cmdRun(rest)
	case "list", "ls":
		return cmdList(rest)
	case "show":
		return cmdShow(rest)
	case "dry-run":
		return cmdDryRun(rest)
	case "login":
		return cmdLogin(rest)
	case "status":
		return cmdStatus(rest)
	case "secret":
		return cmdSecret(rest)
	case "secret-helper":
		return cmdSecretHelper(rest)
	case "secrets":
		return cmdFleetSecrets(rest)
	case "ui":
		return cmdUI(rest)
	case "check":
		return cmdCheck(rest)
	case "plan":
		return cmdPlan(rest)
	case "sync":
		return cmdSync(rest)
	case "pull":
		return cmdPull(rest)
	case "drift":
		return cmdDrift(rest)
	case "migrate":
		return cmdMigrate(rest)
	case "audit":
		return cmdAudit(rest)
	case "doctor":
		return cmdDoctor(rest)
	case "matrix":
		return cmdMatrix(rest)
	case "env":
		return cmdEnv(rest)
	case "herdr":
		return cmdHerdr(rest)
	case "onboard":
		return cmdOnboard(rest)
	case "profile":
		return cmdProfile(rest)
	case "group":
		return cmdGroup(rest)
	case "apps":
		return cmdApps(rest)
	case "install":
		return cmdInstall(rest)
	case "harnesses":
		return cmdHarnesses(rest)
	case "skillshare":
		return cmdSkillshare(rest)
	case "update":
		return cmdUpdate(rest)
	default:
		fmt.Fprintf(os.Stderr, "liv: unknown command %q (run `liv --help`)\n", cmd)
		return 2
	}
}

func printUsage() {
	fmt.Print(`livery (liv) — declarative multi-host agent configuration & profile launcher

Launch an agent profile (forwards all trailing arguments verbatim):
  liv <harness> [--role <r>] [profile] [args...]
                                      e.g. liv claude --role builder
                                      e.g. liv claude gateway --dangerously-skip-permissions
  liv <harness>                       list profiles (claude, codex, opencode, openclaw, agy)

Identity & Hooks (in-session self-service & dynamic role/agent docs):
  liv id [whoami|verify|meta|docs|handoff]
                                      inspect verified identity, update agent meta, write handoff
  liv hook <harness> <event>          harness hook entrypoint (session-start|user-prompt-submit|pre-invocation)

Profiles, groups & onboarding:
  liv onboard [--apply]               guided setup & follow-up checklist
  liv profile <new|edit|rm|list|blueprints>
  liv group <list|set>                manage shared memory/session groups
  liv apps <status|t3|herdr|openclaw> edit/sync T3 Code, Herdr & OpenClaw configs
  liv list [--json] [--harness <h>]   list configured launcher profiles
  liv show <harness> <profile>        show profile metadata and secret refs
  liv dry-run <harness> <profile> ... print resolved argv & env without executing
  liv login <harness> <profile>       run interactive OAuth login for a profile
  liv status                          local liv, profile, secret, and Herdr mod checksum status
  liv secret <set|check|list|rm|import-t3>

Fleet & repo control plane (prefix with -c <ctx> / --context <ctx> to target any context):
  liv ctx [list|use|add|rm|show]      manage named control-plane contexts (~/.config/livery/contexts.toml)
  liv source [list|sync]              list or fetch/pull upstream [sources.*] mounted in inventory.toml
  liv promote <src> <cat:item>        promote a local item onto a clean branch in an upstream source
  liv ui [--port 19400] [--no-open]   open the Livery Meta-UI (wraps stock skillshare ui)
  liv plan [--target <id>] [--force]  preview changes across targets (blocks on target drift unless --force)
  liv sync [--target <id>] [--force]  outward sync: compile & push to environments + tag livery-base / push env branch
  liv drift [--target <id>]           inspect local changes in environments vs livery-base
  liv pull [--target <id>] [--dry-run] backward sync: pull host edits into XDG catalog
  liv migrate [--from <dir>] [--to <dir>] migrate repo data into ~/.local/share/livery
  liv check                           validate inventory.toml, profiles, skills, hooks, launchers
  liv audit [--target <id>]           run stock skillshare security audit on skills
  liv doctor [--target <id>]          check config drift, skillshare, Herdr mod, and secret parity
  liv matrix                          regenerate provenance/matrix.md
  liv secrets <status|sync|import-t3> cross-host secret parity & stdin sync

Environments & Herdr mod:
  liv update [skillshare|harnesses|all] update skillshare and/or harness CLIs across all reachable servers
  liv harnesses [status|update|agents|restart] check/update harness CLIs & restart stale running Herdr agents
  liv skillshare [status|update]      check/update skillshare CLI across all servers (+ Herdr skillshare mod)
  liv install <harness...|all>        install harness CLIs (agy, claude, codex, opencode) locally or with --target/--all
  liv env <discover|probe|add|remove|bootstrap>
  liv herdr <status|install-mod|check-mod|checksum|export-mod|uninstall-mod>
  liv version
`)
}

func optionalRepoRoot() string {
	r, _, err := model.ResolveContextRepo(cliContextOverride, "")
	if err != nil {
		return ""
	}
	return r
}

func mustRepoRoot(explicit string) (string, error) {
	r, _, err := model.ResolveContextRepo(cliContextOverride, explicit)
	return r, err
}

func loadProfilesAndStore() (map[string]map[string]any, *secrets.Store, error) {
	store, err := secrets.NewStore()
	if err != nil {
		return nil, nil, err
	}
	profiles := launcher.LoadAllProfiles(optionalRepoRoot())
	return profiles, store, nil
}

// --- Direct Harness Launching -------------------------------------------------------------------

func cmdHarnessLaunch(harness string, args []string) int {
	profiles, store, err := loadProfilesAndStore()
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv:", err)
		return 1
	}
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		rows := launcher.ListProfileRows(profiles, store, harness)
		if len(rows) == 0 {
			fmt.Fprintf(os.Stderr, "No %s profiles configured.\n", harness)
			return 1
		}
		fmt.Printf("Available %s profiles (usage: liv %s [--role <r>] [profile] [args...]):\n", harness, harness)
		for _, r := range rows {
			sec := ""
			if !r.SecretsOK {
				sec = "  [missing secret]"
			}
			desc := ""
			if r.Description != "" {
				desc = "  — " + r.Description
			}
			fmt.Printf("  %-14s %-16s %-9s%s%s\n", r.Profile, r.AuthMode, r.Mode, desc, sec)
		}
		return 0
	}

	profileName, launchOpts, passArgs, err := parseHarnessLaunchArgs(profiles, harness, args)
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv:", err)
		return 2
	}

	var spec map[string]any
	resolvedProfile := ""
	if profileName != "" {
		spec, err = launcher.ResolveHarnessProfile(profiles, harness, profileName)
		if err != nil {
			fmt.Fprintln(os.Stderr, "liv:", err)
			return 2
		}
		resolvedProfile = fmt.Sprint(spec["profile"])
	} else {
		if defSpec, ok := launcher.ResolveDefaultHarnessProfile(profiles, harness, optionalRepoRoot()); ok {
			spec = defSpec
			resolvedProfile = fmt.Sprint(spec["profile"])
		}
	}

	// Mint a verifiable ephemeral identity for every `liv`-launched harness invocation.
	// Plain ephemeral launches (zero roles/meta/docs) bind session_id silently without prompt noise;
	// launches with `--role`, `--meta`, or `--doc` trigger dynamic hook injection automatically.
	cwd, _ := os.Getwd()
	idStore := identity.NewStore("")
	rec, rawToken, err := idStore.Mint(identity.MintOptions{
		Kind:     "ephemeral",
		Roles:    launchOpts.Roles,
		Harness:  harness,
		Profile:  resolvedProfile,
		CWD:      cwd,
		DocPaths: launchOpts.DocPaths,
		Meta:     launchOpts.Meta,
		RootPID:  os.Getpid(),
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv: identity mint:", err)
		return 1
	}
	identity.SyncHerdrLaunchLabels(rec)
	idEnv := map[string]string{
		identity.EnvIdentityID:    rec.ID,
		identity.EnvIdentityToken: rawToken,
	}

	if spec != nil {
		if err := launcher.ExecProfileWithEnv(spec, passArgs, store, idEnv); err != nil {
			fmt.Fprintln(os.Stderr, "liv:", err)
			return 1
		}
		return 0
	}
	if err := launcher.ExecDirectHarness(harness, passArgs, idEnv); err != nil {
		fmt.Fprintln(os.Stderr, "liv:", err)
		return 1
	}
	return 0
}

func cmdRun(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: liv run <id-or-harness/profile> [--] [args...]")
		return 2
	}
	profiles, store, err := loadProfilesAndStore()
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv:", err)
		return 1
	}
	var spec map[string]any
	var pass []string
	if _, ok := launcher.Drivers[args[0]]; ok && len(args) >= 2 {
		spec, err = launcher.ResolveHarnessProfile(profiles, args[0], args[1])
		pass = args[2:]
	} else {
		spec, err = launcher.ResolveByID(profiles, args[0])
		pass = args[1:]
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv:", err)
		return 2
	}
	if len(pass) > 0 && pass[0] == "--" {
		pass = pass[1:]
	}
	if err := launcher.ExecProfile(spec, pass, store); err != nil {
		fmt.Fprintln(os.Stderr, "liv:", err)
		return 1
	}
	return 0
}

// --- Runtime Profile Inspection -----------------------------------------------------------------

func cmdList(args []string) int {
	fs := flag.NewFlagSet("list", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "output JSON")
	harnessFilter := fs.String("harness", "", "filter by harness")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	profiles, store, err := loadProfilesAndStore()
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv:", err)
		return 1
	}
	rows := launcher.ListProfileRows(profiles, store, *harnessFilter)
	if *asJSON {
		if rows == nil {
			rows = []launcher.ProfileListRow{}
		}
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(rows)
		return 0
	}
	if len(rows) == 0 {
		fmt.Println("No launcher profiles found.")
		return 0
	}
	fmt.Printf("%-26s %-16s %-10s %-8s %s\n", "COMMAND", "AUTH", "MODE", "SECRETS", "DESCRIPTION")
	for _, r := range rows {
		sec := "ok"
		if !r.SecretsOK {
			sec = "MISSING"
		}
		fmt.Printf("%-26s %-16s %-10s %-8s %s\n", strings.Join(r.Command, " "), r.AuthMode, r.Mode, sec, r.Description)
	}
	return 0
}

func resolveProfileArgs(profiles map[string]map[string]any, args []string) (map[string]any, []string, error) {
	if len(args) == 0 {
		return nil, nil, fmt.Errorf("profile name required (e.g. `claude gateway` or `claude-gateway`)")
	}
	if _, ok := launcher.Drivers[args[0]]; ok && len(args) >= 2 {
		sp, err := launcher.ResolveHarnessProfile(profiles, args[0], args[1])
		return sp, args[2:], err
	}
	sp, err := launcher.ResolveByID(profiles, args[0])
	return sp, args[1:], err
}

func cmdShow(args []string) int {
	profiles, store, err := loadProfilesAndStore()
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv:", err)
		return 1
	}
	spec, _, err := resolveProfileArgs(profiles, args)
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv:", err)
		return 2
	}
	h := fmt.Sprint(spec["harness"])
	drv := launcher.Drivers[h]
	req := map[string]string{}
	if drv != nil {
		req = drv.RequiredSecrets(spec)
	}
	secState := map[string]string{}
	for k, ref := range req {
		if store.Exists(ref, nil) {
			secState[k] = ref + " (present)"
		} else {
			secState[k] = ref + " (MISSING)"
		}
	}
	out := map[string]any{
		"id":          spec["id"],
		"harness":     h,
		"profile":     spec["profile"],
		"command":     []string{"liv", h, fmt.Sprint(spec["profile"])},
		"auth_mode":   spec["auth_mode"],
		"mode":        spec["mode"],
		"source":      spec["_source"],
		"path":        spec["_path"],
		"description": spec["description"],
		"secrets":     secState,
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(out)
	return 0
}

func cmdDryRun(args []string) int {
	profiles, store, err := loadProfilesAndStore()
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv:", err)
		return 1
	}
	var spec map[string]any
	var rest []string
	var launchOpts harnessLaunchOpts
	var harness string
	if len(args) > 0 {
		h := args[0]
		if h == "antigravity" {
			h = "agy"
		}
		if _, isHarness := launcher.Drivers[h]; isHarness {
			harness = h
			pName, opts, pass, perr := parseHarnessLaunchArgs(profiles, h, args[1:])
			if perr != nil {
				fmt.Fprintln(os.Stderr, "liv:", perr)
				return 2
			}
			launchOpts = opts
			rest = pass
			if pName != "" {
				spec, err = launcher.ResolveHarnessProfile(profiles, h, pName)
				if err != nil {
					fmt.Fprintln(os.Stderr, "liv:", err)
					return 2
				}
			} else if defSpec, ok := launcher.ResolveDefaultHarnessProfile(profiles, h, optionalRepoRoot()); ok {
				spec = defSpec
			}
		}
	}
	if spec == nil && harness == "" {
		spec, rest, err = resolveProfileArgs(profiles, args)
		if err != nil {
			fmt.Fprintln(os.Stderr, "liv:", err)
			return 2
		}
		if len(rest) > 0 && rest[0] == "--" {
			rest = rest[1:]
		}
		harness = fmt.Sprint(spec["harness"])
	}

	drv := launcher.Drivers[harness]
	var plan *launcher.LaunchPlan
	if spec != nil {
		plan, err = drv.BuildPlan(spec, rest, launcher.EnvMap(), true)
		if err != nil {
			fmt.Fprintln(os.Stderr, "liv:", err)
			return 1
		}
	} else {
		bin := launcher.TryResolveBinary(drv.DefaultBinary(), launcher.EnvMap())
		plan = &launcher.LaunchPlan{
			Harness: harness,
			Binary:  bin,
			Argv:    append([]string{bin}, rest...),
			EnvSet:  map[string]string{},
		}
	}
	secStatus := map[string]string{}
	for k, ref := range plan.EnvSecretRefs {
		if store.Exists(ref, nil) {
			secStatus[k] = ref + " (present)"
		} else {
			secStatus[k] = ref + " (MISSING)"
		}
	}
	out := map[string]any{
		"binary":      plan.Binary,
		"argv":        plan.Argv,
		"env_set":     plan.EnvSet,
		"env_unset":   plan.EnvUnset,
		"env_secrets": secStatus,
		"home":        plan.HomeInfo,
		"notes":       plan.Notes,
	}
	if launchOpts.hasIdentityFlags() {
		cwd, _ := os.Getwd()
		previewRec := &identity.Record{
			ID:       "eph_<preview>",
			Kind:     "ephemeral",
			Roles:    launchOpts.Roles,
			Harness:  harness,
			Profile:  plan.ProfileName,
			CWD:      cwd,
			DocPaths: launchOpts.DocPaths,
			Meta:     launchOpts.Meta,
		}
		out["identity"] = map[string]any{
			"kind":      "ephemeral",
			"roles":     launchOpts.Roles,
			"meta":      launchOpts.Meta,
			"doc_paths": launchOpts.DocPaths,
			"docs":      identity.DiscoverDocs(previewRec, cwd, optionalRepoRoot()),
		}
	}
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(out)
	return 0
}

func cmdLogin(args []string) int {
	profiles, store, err := loadProfilesAndStore()
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv:", err)
		return 1
	}
	spec, _, err := resolveProfileArgs(profiles, args)
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv:", err)
		return 2
	}
	if err := launcher.RunLogin(spec, store); err != nil {
		fmt.Fprintln(os.Stderr, "liv:", err)
		return 1
	}
	return 0
}

func cmdStatus(_ []string) int {
	profiles, store, err := loadProfilesAndStore()
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv:", err)
		return 1
	}
	rows := launcher.ListProfileRows(profiles, store, "")
	ssBin, ssVer := skillshare.LocalVersion("")
	hs := herdr.Status("")
	fmt.Printf("livery (liv) %s\n", version.Version)
	fmt.Printf("  secrets backend : %s\n", store.Backend)
	fmt.Printf("  profiles loaded : %d\n", len(rows))
	if ssBin != "" {
		fmt.Printf("  skillshare      : %s (%s)\n", ssVer, ssBin)
	} else {
		fmt.Printf("  skillshare      : not installed\n")
	}
	if hs.HerdrPresent {
		shortExp := hs.ExpectedSHA256
		if len(shortExp) > 12 {
			shortExp = shortExp[:12]
		}
		state := "outdated"
		if hs.Installed && hs.UpToDate {
			state = "up-to-date"
		} else if !hs.Installed {
			state = "not-installed"
		}
		fmt.Printf("  herdr mod       : %s (sha256:%s, key_bound=%v)\n", state, shortExp, hs.KeyBound)
	}
	if r, ctx, err := model.ResolveContextRepo(cliContextOverride, ""); err == nil && r != "" {
		if ctx != "" {
			fmt.Printf("  context         : %s\n", ctx)
		}
		fmt.Printf("  repo root       : %s\n", r)
	}
	return 0
}

// --- Local Secrets & apiKeyHelper ---------------------------------------------------------------

func cmdSecretHelper(args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "usage: liv secret-helper <ref>")
		return 2
	}
	store, err := secrets.NewStore()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	val, err := store.Resolve(args[0], nil)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	_, _ = io.WriteString(os.Stdout, val)
	return 0
}

func readSecretHidden(prompt string) (string, error) {
	fi, err := os.Stdin.Stat()
	if err == nil && (fi.Mode()&os.ModeCharDevice) == 0 {
		b, err := io.ReadAll(os.Stdin)
		if err != nil {
			return "", err
		}
		return strings.TrimRight(string(b), "\r\n"), nil
	}
	fmt.Fprint(os.Stderr, prompt)
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		// Fallback to stdin line read if no /dev/tty
		sc := bufio.NewScanner(os.Stdin)
		if sc.Scan() {
			return strings.TrimRight(sc.Text(), "\r\n"), nil
		}
		return "", fmt.Errorf("no input")
	}
	defer tty.Close()
	sttyOff := exec.Command("stty", "-echo")
	sttyOff.Stdin = tty
	_ = sttyOff.Run()
	defer func() {
		sttyOn := exec.Command("stty", "echo")
		sttyOn.Stdin = tty
		_ = sttyOn.Run()
		fmt.Fprintln(os.Stderr)
	}()
	r := bufio.NewReader(tty)
	line, err := r.ReadString('\n')
	if err != nil && len(line) == 0 {
		return "", err
	}
	return strings.TrimRight(line, "\r\n"), nil
}

func cmdSecret(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: liv secret <set|check|list|rm|import-t3>")
		return 2
	}
	store, err := secrets.NewStore()
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv:", err)
		return 1
	}
	sub := args[0]
	rest := args[1:]
	switch sub {
	case "set":
		fs := flag.NewFlagSet("secret set", flag.ContinueOnError)
		fromStdin := fs.Bool("stdin", false, "read value from stdin")
		if err := fs.Parse(rest); err != nil || fs.NArg() != 1 {
			fmt.Fprintln(os.Stderr, "usage: liv secret set <name> [--stdin]")
			return 2
		}
		name := fs.Arg(0)
		var val string
		if *fromStdin {
			b, err := io.ReadAll(os.Stdin)
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			val = strings.TrimRight(string(b), "\r\n")
		} else {
			val, err = readSecretHidden(fmt.Sprintf("Enter secret value for store:%s: ", name))
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
		}
		if err := store.SetManaged(name, val); err != nil {
			fmt.Fprintln(os.Stderr, "liv:", err)
			return 1
		}
		fmt.Printf("Stored store:%s in %s backend.\n", name, store.Backend)
		return 0
	case "check":
		if len(rest) != 1 {
			fmt.Fprintln(os.Stderr, "usage: liv secret check <name-or-ref>")
			return 2
		}
		ref := rest[0]
		if !strings.Contains(ref, ":") {
			ref = "store:" + ref
		}
		if store.Exists(ref, nil) {
			fmt.Printf("%s: present (%s)\n", ref, store.Backend)
			return 0
		}
		fmt.Printf("%s: MISSING\n", ref)
		return 1
	case "list", "ls":
		recs := store.ListManaged()
		if len(recs) == 0 {
			fmt.Printf("No managed secrets recorded (%s backend).\n", store.Backend)
			return 0
		}
		for _, r := range recs {
			st := "present"
			if !r.Present {
				st = "MISSING"
			}
			fmt.Printf("  store:%-28s %-8s (%s)\n", r.Name, st, r.Backend)
		}
		return 0
	case "rm", "delete":
		if len(rest) != 1 {
			fmt.Fprintln(os.Stderr, "usage: liv secret rm <name>")
			return 2
		}
		ok, err := store.RemoveManaged(rest[0])
		if err != nil {
			fmt.Fprintln(os.Stderr, "liv:", err)
			return 1
		}
		if ok {
			fmt.Printf("Removed store:%s\n", rest[0])
		} else {
			fmt.Printf("store:%s was not present\n", rest[0])
		}
		return 0
	case "import-t3":
		return cmdImportT3(store, rest)
	default:
		fmt.Fprintf(os.Stderr, "liv secret: unknown subcommand %q\n", sub)
		return 2
	}
}

func cmdImportT3(store *secrets.Store, args []string) int {
	fs := flag.NewFlagSet("import-t3", flag.ContinueOnError)
	t3Dir := fs.String("t3-dir", "", "path to ~/.t3/userdata")
	dryRun := fs.Bool("dry-run", false, "preview without writing")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	res, err := secrets.ImportT3Secrets(store, *t3Dir, nil, *dryRun)
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv:", err)
		return 1
	}
	if len(res) == 0 {
		fmt.Println("No T3 Code secrets found.")
		return 0
	}
	for _, r := range res {
		fmt.Printf("  store:%-28s %-14s (%s) <- %s\n", r.Name, r.Action, r.Backend, strings.Join(r.Sources, ", "))
	}
	return 0
}

// --- Fleet Control Plane ------------------------------------------------------------------------

func selectTargets(repo *model.Repo, targetID string) ([]*model.Target, error) {
	if targetID == "" {
		return repo.Targets, nil
	}
	t, err := repo.Target(targetID)
	if err != nil {
		return nil, err
	}
	return []*model.Target{t}, nil
}

func cmdCheck(args []string) int {
	fs := flag.NewFlagSet("check", flag.ContinueOnError)
	repoFlag := fs.String("repo", "", "path to livery repo")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	root, err := mustRepoRoot(*repoFlag)
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv:", err)
		return 1
	}
	errs := model.CheckRepo(root)
	if len(errs) > 0 {
		for _, e := range errs {
			fmt.Fprintln(os.Stderr, "ERROR:", e)
		}
		return 1
	}
	fmt.Println("check: ok")
	return 0
}

func cmdPlan(args []string) int {
	fs := flag.NewFlagSet("plan", flag.ContinueOnError)
	targetID := fs.String("target", "", "single target id")
	force := fs.Bool("force", false, "override target-side drift and unmanaged path conflicts (still backs up)")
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
	targets, err := selectTargets(repo, *targetID)
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv:", err)
		return 2
	}
	rc := 0
	for _, t := range targets {
		tp := fleet.PlanTargetWithOptions(repo, t, fleet.PlanOptions{Force: *force})
		fmt.Println(fleet.FormatPlan(tp))
		if tp.Error != "" || len(tp.By("!")) > 0 {
			rc = 1
		}
	}
	return rc
}

func cmdSync(args []string) int {
	fs := flag.NewFlagSet("sync", flag.ContinueOnError)
	targetID := fs.String("target", "", "single target id")
	allowDirty := fs.Bool("allow-dirty", false, "sync even with uncommitted git changes")
	force := fs.Bool("force", false, "override target-side drift, unmanaged paths, and remote branch conflicts (backs up overwritten files)")
	repoFlag := fs.String("repo", "", "path to livery repo")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	root, err := mustRepoRoot(*repoFlag)
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv:", err)
		return 1
	}
	if errs := model.CheckRepo(root); len(errs) > 0 {
		for _, e := range errs {
			fmt.Fprintln(os.Stderr, "ERROR:", e)
		}
		return 1
	}
	if !*allowDirty {
		if out, err := exec.Command("git", "-C", root, "status", "--porcelain").Output(); err == nil && strings.TrimSpace(string(out)) != "" {
			fmt.Fprintln(os.Stderr, "liv sync: git working tree is dirty (commit changes or pass --allow-dirty)")
			return 1
		}
	}
	repo, err := model.LoadRepo(root)
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv:", err)
		return 1
	}
	targets, err := selectTargets(repo, *targetID)
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv:", err)
		return 2
	}
	commit := repo.HeadCommit()
	rc := 0
	for _, t := range targets {
		tp := fleet.PlanTargetWithOptions(repo, t, fleet.PlanOptions{Force: *force})
		fmt.Println(fleet.FormatPlan(tp))
		if tp.Error != "" {
			rc = 1
			continue
		}
		if err := fleet.SyncTargetWithOptions(repo, tp, commit, *force); err != nil {
			fmt.Fprintln(os.Stderr, "ERROR:", err)
			rc = 1
			continue
		}
		fmt.Printf("  synced %s\n", t.ID)
	}
	return rc
}

func cmdPull(args []string) int {
	fs := flag.NewFlagSet("pull", flag.ContinueOnError)
	targetID := fs.String("target", "", "single target id")
	dryRun := fs.Bool("dry-run", false, "preview changes without writing to the repo")
	delExtra := fs.Bool("delete", false, "delete repo skills absent from the target (default: additive)")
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
	targets, err := selectTargets(repo, *targetID)
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv:", err)
		return 2
	}
	rc := 0
	for _, t := range targets {
		res := fleet.PullTarget(repo, t, *dryRun, *delExtra)
		if !res.OK {
			fmt.Fprintf(os.Stderr, "ERROR %s: %s\n", t.ID, res.Error)
			rc = 1
			continue
		}
		fmt.Println(res.Message)
		for _, ln := range res.SkillsChanged {
			fmt.Printf("  %s\n", ln)
		}
	}
	return rc
}

func cmdDrift(args []string) int {
	fs := flag.NewFlagSet("drift", flag.ContinueOnError)
	targetID := fs.String("target", "", "single environment id")
	asJSON := fs.Bool("json", false, "output JSON")
	repoFlag := fs.String("repo", "", "path to livery data home")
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
	targets, err := selectTargets(repo, *targetID)
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv:", err)
		return 2
	}
	var reps []fleet.EnvDriftReport
	hasAny := false
	for _, t := range targets {
		r := fleet.InspectEnvDrift(repo, t)
		reps = append(reps, r)
		if r.HasDrift || !r.OK {
			hasAny = true
		}
	}
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(reps)
	} else {
		for _, r := range reps {
			if !r.OK {
				fmt.Printf("== %s: ERROR %s\n", r.Target, r.Error)
				continue
			}
			if !r.HasBase {
				fmt.Printf("== %s: no livery-base tag yet (run `liv sync --target %s`)\n", r.Target, r.Target)
				continue
			}
			if !r.HasDrift {
				fmt.Printf("== %s: clean (livery-base %s)\n", r.Target, r.BaseSHA)
				continue
			}
			fmt.Printf("== %s: %d local change(s) since %s\n", r.Target, len(r.Items), r.BaseSHA)
			for _, it := range r.Items {
				fmt.Printf("  [%s/%s] %s — %s (default: %s)\n", it.Category, it.Kind, it.Name, it.Detail, it.DefaultAct)
			}
		}
	}
	if hasAny {
		return 1
	}
	return 0
}

func cmdMigrate(args []string) int {
	fs := flag.NewFlagSet("migrate", flag.ContinueOnError)
	fromDir := fs.String("from", ".", "source repo directory")
	toDir := fs.String("to", model.DefaultDataHome(), "destination XDG data home")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if err := fleet.MigrateToXDG(*fromDir, *toDir); err != nil {
		fmt.Fprintln(os.Stderr, "liv migrate:", err)
		return 1
	}
	fmt.Printf("Migrated livery control plane into %s\n", *toDir)
	fmt.Printf("  Skillshare catalog repo : %s\n", skillshare.CatalogDir(*toDir))
	fmt.Printf("  Env local overrides     : %s\n", filepath.Join(*toDir, "env-overrides"))
	return 0
}

func cmdAudit(args []string) int {
	fs := flag.NewFlagSet("audit", flag.ContinueOnError)
	targetID := fs.String("target", "", "single target id")
	threshold := fs.String("threshold", "", "severity threshold (critical|high|medium|low)")
	profile := fs.String("profile", "", "audit profile (default|strict|permissive)")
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
	rep := skillshare.RunAudit(repo, *targetID, *threshold, *profile, "")
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		_ = enc.Encode(rep)
	} else {
		fmt.Printf("== skillshare audit (%s)\n", rep.Scope)
		if rep.Error != "" {
			fmt.Fprintln(os.Stderr, "  ERROR:", rep.Error)
		} else {
			for _, r := range rep.Results {
				name := fmt.Sprint(r["skillName"])
				fsList, _ := r["findings"].([]any)
				if len(fsList) == 0 {
					fmt.Printf("  [OK ] %s\n", name)
				} else {
					fmt.Printf("  [!! ] %s (%d finding(s))\n", name, len(fsList))
				}
			}
			fmt.Printf("  summary: %v\n", rep.Summary)
		}
	}
	if rep.OK {
		return 0
	}
	if rep.RC > 0 {
		return rep.RC
	}
	return 1
}

func cmdDoctor(args []string) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	targetID := fs.String("target", "", "single target id")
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
	targets, err := selectTargets(repo, *targetID)
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv:", err)
		return 2
	}
	out, ok := fleet.RunDoctorReport(repo, targets)
	fmt.Println(out)
	if !ok {
		return 1
	}
	return 0
}

func cmdMatrix(args []string) int {
	fs := flag.NewFlagSet("matrix", flag.ContinueOnError)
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
	out, err := render.BuildMatrix(repo)
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv:", err)
		return 1
	}
	fmt.Printf("wrote %s\n", out)
	return 0
}

func cmdFleetSecrets(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: liv secrets <status|sync|import-t3> [--target <id>]")
		return 2
	}
	sub := args[0]
	rest := args[1:]
	if sub == "import-t3" {
		store, err := secrets.NewStore()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		return cmdImportT3(store, rest)
	}
	fs := flag.NewFlagSet("secrets "+sub, flag.ContinueOnError)
	targetID := fs.String("target", "", "single target id")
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
	targets, err := selectTargets(repo, *targetID)
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv:", err)
		return 2
	}
	switch sub {
	case "status":
		rows := fleet.CheckSecretsStatus(repo, targets)
		rc := 0
		for _, r := range rows {
			fmt.Printf("== %s (%s)\n", r.Target, r.Backend)
			if r.Error != "" {
				fmt.Printf("  [ERR] %s\n", r.Error)
				rc = 1
				continue
			}
			if len(r.Refs) == 0 {
				fmt.Println("  (no launcher secrets required)")
				continue
			}
			for _, ref := range r.Refs {
				tag := "OK "
				if !ref.OK {
					tag = "ERR"
					rc = 1
				}
				fmt.Printf("  [%s] %-34s %-16s %s\n", tag, ref.Ref, ref.Profile, ref.Label)
			}
		}
		return rc
	case "sync":
		store, err := secrets.NewStore()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		rc := 0
		for _, t := range targets {
			refs := fleet.TargetSecretRefs(repo, t)
			toPush := map[string]string{}
			for _, item := range refs {
				scheme, name, err := secrets.ParseRef(item.Ref)
				if err != nil || scheme != "store" {
					continue
				}
				if _, already := toPush[name]; already {
					continue
				}
				val, err := store.Resolve(item.Ref, nil)
				if err != nil {
					fmt.Fprintf(os.Stderr, "%s: local secret %s missing (run `liv secret set %s`)\n", t.ID, item.Ref, name)
					rc = 1
					continue
				}
				toPush[name] = val
			}
			if len(toPush) == 0 {
				continue
			}
			resp, err := remote.RunAgent(t, remote.AgentRequest{
				Op:      "secrets_put",
				Secrets: toPush,
			}, 60*time.Second)
			if err != nil || !resp.OK {
				msg := ""
				if err != nil {
					msg = err.Error()
				} else {
					msg = resp.Error
				}
				fmt.Fprintf(os.Stderr, "%s: secrets sync failed: %s\n", t.ID, msg)
				rc = 1
				continue
			}
			names := make([]string, 0, len(toPush))
			for k := range toPush {
				names = append(names, "store:"+k)
			}
			sort.Strings(names)
			fmt.Printf("== %s: synced %d secret(s) (%s)\n", t.ID, len(names), strings.Join(names, ", "))
		}
		return rc
	default:
		fmt.Fprintf(os.Stderr, "liv secrets: unknown subcommand %q\n", sub)
		return 2
	}
}

// --- Meta-UI ------------------------------------------------------------------------------------

func cmdUI(args []string) int {
	fs := flag.NewFlagSet("ui", flag.ContinueOnError)
	host := fs.String("host", "127.0.0.1", "bind host")
	port := fs.Int("port", 19400, "bind port")
	noOpen := fs.Bool("no-open", false, "do not open browser")
	repoFlag := fs.String("repo", "", "path to livery repo")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	root, ctxName, err := model.ResolveContextRepo(cliContextOverride, *repoFlag)
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv:", err)
		return 1
	}
	srv, err := ui.NewServerWithContext(root, ctxName, *host, *port)
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv ui:", err)
		return 1
	}
	if ctxName != "" {
		fmt.Printf("livery ui listening on %s (context: %s, repo: %s)\n", srv.URL(), ctxName, root)
	} else {
		fmt.Printf("livery ui listening on %s (repo: %s)\n", srv.URL(), root)
	}
	if !*noOpen {
		openBrowser(srv.URL())
	}
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	reloadCh := make(chan string, 1)

	// Auto-reload when the installed `liv` binary on disk is atomically replaced (`make install`)
	if exePath, err := os.Executable(); err == nil && exePath != "" {
		if origInfo, err := os.Stat(exePath); err == nil {
			go func() {
				tk := time.NewTicker(1500 * time.Millisecond)
				defer tk.Stop()
				for range tk.C {
					curInfo, err := os.Stat(exePath)
					if err != nil {
						continue
					}
					if !os.SameFile(origInfo, curInfo) || !curInfo.ModTime().Equal(origInfo.ModTime()) {
						select {
						case reloadCh <- exePath:
						default:
						}
						return
					}
				}
			}()
		}
	}

	var reexecPath string
	go func() {
		select {
		case <-sigCh:
			fmt.Fprintln(os.Stderr, "\nStopping livery ui…")
			_ = srv.Close()
		case p := <-reloadCh:
			reexecPath = p
			fmt.Fprintln(os.Stderr, "\nDetected updated liv binary — reloading livery ui…")
			_ = srv.Close()
		}
	}()
	if err := srv.Serve(); err != nil && !strings.Contains(err.Error(), "Server closed") {
		fmt.Fprintln(os.Stderr, "liv ui:", err)
		return 1
	}
	if reexecPath != "" {
		nextArgs := []string{os.Args[0]}
		if cliContextOverride != "" {
			nextArgs = append(nextArgs, "-c", cliContextOverride)
		}
		nextArgs = append(nextArgs, "ui")
		nextArgs = append(nextArgs, args...)
		hasNoOpen := false
		for _, a := range args {
			if a == "--no-open" || a == "-no-open" {
				hasNoOpen = true
				break
			}
		}
		if !hasNoOpen {
			nextArgs = append(nextArgs, "--no-open")
		}
		_ = syscall.Exec(reexecPath, nextArgs, os.Environ())
	}
	return 0
}

func openBrowser(u string) {
	switch runtime.GOOS {
	case "darwin":
		_ = exec.Command("open", u).Start()
	case "linux":
		_ = exec.Command("xdg-open", u).Start()
	}
}

// --- Environment Discovery & Management ---------------------------------------------------------

func cmdEnv(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: liv env <discover|probe|add|remove|bootstrap>")
		return 2
	}
	sub := args[0]
	rest := args[1:]
	switch sub {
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
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(hosts)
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
		if err := fs.Parse(rest); err != nil || fs.NArg() != 1 {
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
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(map[string]any{"probe": pr, "suggested": spec})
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
		if err := fs.Parse(rest); err != nil || fs.NArg() != 1 {
			fmt.Fprintln(os.Stderr, "usage: liv env add <ssh-or-local> [--id <id>] [--profiles base] [--targets claude,codex]")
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
		fmt.Printf("Added %s (%s) to %s\n", spec.ID, spec.SSH, filepath.Join(root, "inventory.toml"))
		fmt.Printf("Next: liv env bootstrap %s --skillshare && liv plan --target %s && liv sync --target %s\n", spec.ID, spec.ID, spec.ID)
		return 0

	case "remove", "rm":
		fs := flag.NewFlagSet("env remove", flag.ContinueOnError)
		repoFlag := fs.String("repo", "", "path to livery repo")
		if err := fs.Parse(rest); err != nil || fs.NArg() != 1 {
			fmt.Fprintln(os.Stderr, "usage: liv env remove <target-id>")
			return 2
		}
		root, err := mustRepoRoot(*repoFlag)
		if err != nil {
			fmt.Fprintln(os.Stderr, "liv:", err)
			return 1
		}
		if err := model.RemoveTargetFromInventory(root, fs.Arg(0)); err != nil {
			fmt.Fprintln(os.Stderr, "liv env remove:", err)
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
		if err := fs.Parse(rest); err != nil || (!*allFlag && fs.NArg() != 1) {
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
		fmt.Fprintf(os.Stderr, "liv env: unknown subcommand %q\n", sub)
		return 2
	}
}

// --- Herdr Launcher Mod Management --------------------------------------------------------------

func cmdHerdr(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: liv herdr <status|install-mod|check-mod|checksum|export-mod|uninstall-mod>")
		return 2
	}
	sub := args[0]
	rest := args[1:]
	switch sub {
	case "checksum":
		return cmdHerdrChecksum(rest)
	case "export-mod":
		return cmdHerdrExportMod(rest)
	case "status":
		fs := flag.NewFlagSet("herdr status", flag.ContinueOnError)
		herdrDir := fs.String("herdr-dir", "", "Herdr config dir (default ~/.config/herdr-app)")
		asJSON := fs.Bool("json", false, "output JSON")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		st := herdr.Status(*herdrDir)
		if *asJSON {
			enc := json.NewEncoder(os.Stdout)
			enc.SetIndent("", "  ")
			_ = enc.Encode(st)
			return 0
		}
		fmt.Printf("Herdr config     : %s (present=%v)\n", st.HerdrDir, st.HerdrPresent)
		fmt.Printf("Mod dir          : %s (installed=%v)\n", st.ModDir, st.Installed)
		fmt.Printf("Bundled SHA-256  : %s\n", st.ExpectedSHA256)
		if st.InstalledSHA256 != "" {
			fmt.Printf("Installed SHA-256: %s (up_to_date=%v)\n", st.InstalledSHA256, st.UpToDate)
		}
		if len(st.DriftedFiles) > 0 {
			fmt.Printf("Drifted files    : %s\n", strings.Join(st.DriftedFiles, ", "))
		}
		if st.SymlinkTarget != "" {
			fmt.Printf("Symlink          : -> %s\n", st.SymlinkTarget)
		}
		fmt.Printf("Compat alias     : agent-launcher -> livery-launcher (%v)\n", st.CompatAlias)
		fmt.Printf("Harnesses mod    : %s (installed=%v, docked=%v)\n", herdr.HarnessesModName, st.HarnessesModInstalled, st.DockedLayouts)
		fmt.Printf("Keybinding       : cmd-shift-n = %q (bound=%v)\n", st.KeyValue, st.KeyBound)
		return 0

	case "install-mod":
		fs := flag.NewFlagSet("herdr install-mod", flag.ContinueOnError)
		herdrDir := fs.String("herdr-dir", "", "Herdr config dir")
		symlink := fs.Bool("symlink", false, "symlink to livery repo source for development")
		noCompat := fs.Bool("no-compat-alias", false, "do not maintain agent-launcher compatibility symlink")
		noKeys := fs.Bool("no-keys", false, "do not update keys.json")
		noDock := fs.Bool("no-dock", false, "do not dock livery-harnesses bar into custom Herdr layouts")
		repoFlag := fs.String("repo", "", "path to livery repo (for --symlink)")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		repoRoot := *repoFlag
		if *symlink && repoRoot == "" {
			repoRoot = optionalRepoRoot()
		}
		st, err := herdr.InstallMod(herdr.InstallOptions{
			HerdrDir:      *herdrDir,
			RepoRoot:      repoRoot,
			Symlink:       *symlink,
			CompatAlias:   !*noCompat,
			UpdateKeys:    !*noKeys,
			DockHarnesses: !*noDock,
		})
		if err != nil {
			fmt.Fprintln(os.Stderr, "liv herdr install-mod:", err)
			return 1
		}
		fmt.Printf("Installed %s & %s into %s (sha256:%s)\n", herdr.ModName, herdr.HarnessesModName, filepath.Dir(st.ModDir), st.ExpectedSHA256[:12])
		if st.CompatAlias {
			fmt.Println("  maintained compat symlink: agent-launcher -> livery-launcher")
		}
		if st.KeyBound {
			fmt.Printf("  bound cmd-shift-n -> mod.open:%s, cmd-shift-u -> mod.open:%s in keys.json\n", herdr.ModName, herdr.HarnessesModName)
		}
		if len(st.DockedLayouts) > 0 {
			fmt.Printf("  docked %s sidebar bar into layout(s): %s\n", herdr.HarnessesModName, strings.Join(st.DockedLayouts, ", "))
		}
		if st.HerdrAppBin != "" {
			for _, md := range []string{st.ModDir, filepath.Join(filepath.Dir(st.ModDir), herdr.HarnessesModName)} {
				if out, err := herdr.CheckMod(md); err == nil {
					fmt.Printf("  %s\n", out)
				} else {
					fmt.Fprintf(os.Stderr, "  herdr-app check warning: %s\n", out)
				}
			}
		}
		return 0

	case "check-mod":
		fs := flag.NewFlagSet("herdr check-mod", flag.ContinueOnError)
		modDir := fs.String("mod-dir", "", "mod directory to check")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		out, err := herdr.CheckMod(*modDir)
		if out != "" {
			fmt.Println(out)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "liv herdr check-mod:", err)
			return 1
		}
		return 0

	case "uninstall-mod":
		fs := flag.NewFlagSet("herdr uninstall-mod", flag.ContinueOnError)
		herdrDir := fs.String("herdr-dir", "", "Herdr config dir")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		if err := herdr.UninstallMod(*herdrDir); err != nil {
			fmt.Fprintln(os.Stderr, "liv herdr uninstall-mod:", err)
			return 1
		}
		fmt.Println("Uninstalled livery-launcher mod from Herdr.")
		return 0

	default:
		fmt.Fprintf(os.Stderr, "liv herdr: unknown subcommand %q\n", sub)
		return 2
	}
}

func cmdInstall(args []string) int {
	fs := flag.NewFlagSet("install", flag.ContinueOnError)
	targetID := fs.String("target", "", "install on a specific target id from inventory.toml")
	allTargets := fs.Bool("all", false, "install across all targets in inventory.toml")
	force := fs.Bool("force", false, "reinstall even if binary is already present")
	repoFlag := fs.String("repo", "", "path to livery repo")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	positional := fs.Args()
	if len(positional) == 0 && !*allTargets && *targetID == "" {
		fmt.Fprintln(os.Stderr, "usage: liv install [--target <id>|--all] [--force] <agy|claude|codex|opencode|openclaw|all...>")
		return 2
	}

	expandNames := func(raw []string) ([]string, error) {
		var out []string
		for _, r := range raw {
			if r == "all" {
				out = append(out, "claude", "codex", "agy", "opencode")
				continue
			}
			h := launcher.NormalizeHarnessName(r)
			if !launcher.CanInstallHarness(h) {
				return nil, fmt.Errorf("unsupported harness %q (supported: agy, claude, codex, opencode, openclaw, all)", r)
			}
			out = append(out, h)
		}
		return out, nil
	}

	// Local-only mode when neither --target nor --all is given
	if !*allTargets && *targetID == "" {
		harnesses, err := expandNames(positional)
		if err != nil {
			fmt.Fprintln(os.Stderr, "liv install:", err)
			return 2
		}
		rc := 0
		seen := map[string]bool{}
		for _, h := range harnesses {
			if seen[h] {
				continue
			}
			seen[h] = true
			res, ierr := launcher.InstallHarnessLocal(h, launcher.BinDir(), os.Stderr, *force)
			if ierr != nil {
				fmt.Fprintf(os.Stderr, "liv install %s: %v\n", h, ierr)
				rc = 1
				continue
			}
			fmt.Printf("%-10s [%-9s] %s (%s)\n", res.Harness, res.Status, res.Bin, res.Version)
		}
		return rc
	}

	root, err := mustRepoRoot(*repoFlag)
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv install:", err)
		return 1
	}
	repo, err := model.LoadRepo(root)
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv install:", err)
		return 1
	}
	var targets []*model.Target
	if *allTargets {
		targets = repo.Targets
	} else {
		targets, err = selectTargets(repo, *targetID)
		if err != nil {
			fmt.Fprintln(os.Stderr, "liv install:", err)
			return 2
		}
	}
	var explicit []string
	if len(positional) > 0 {
		explicit, err = expandNames(positional)
		if err != nil {
			fmt.Fprintln(os.Stderr, "liv install:", err)
			return 2
		}
	}
	rc := 0
	for _, t := range targets {
		list := explicit
		if len(list) == 0 {
			list = fleet.TargetHarnesses(repo, t)
		}
		fmt.Printf("== %s (%s)\n", t.ID, t.SSH)
		hrs, herr := remote.EnsureHarnesses(t, list, *force)
		for _, hr := range hrs {
			if hr.OK {
				fmt.Printf("  %-10s [%-9s] %s (%s)\n", hr.Harness, hr.Status, hr.Bin, hr.Version)
			}
		}
		if herr != nil {
			fmt.Fprintf(os.Stderr, "  ERROR: %v\n", herr)
			rc = 1
		}
	}
	return rc
}

func cmdHarnesses(args []string) int {
	sub := "status"
	rest := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		switch args[0] {
		case "status", "ls", "list", "check":
			sub = "status"
			rest = args[1:]
		case "update", "upgrade":
			sub = "update"
			rest = args[1:]
		case "agents", "running", "stale":
			sub = "agents"
			rest = args[1:]
		case "restart":
			sub = "restart"
			rest = args[1:]
		}
	}

	if sub == "agents" {
		fs := flag.NewFlagSet("harnesses agents", flag.ContinueOnError)
		showAll := fs.Bool("all", false, "show up-to-date running agents too")
		jsonOut := fs.Bool("json", false, "output JSON")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		latest := fleet.FetchLatestHarnessVersions(ctx)
		agents := fleet.CheckRunningAgents(ctx, latest)
		if *jsonOut {
			b, _ := json.MarshalIndent(agents, "", "  ")
			fmt.Println(string(b))
			return 0
		}
		stale := 0
		for _, a := range agents {
			if a.Stale {
				stale++
			}
			if !*showAll && !a.Stale && a.Scheduled == nil {
				continue
			}
			mark := "✓"
			if a.Stale {
				mark = "↻"
			}
			schedNote := ""
			if a.Scheduled != nil {
				schedNote = fmt.Sprintf("  [%s: %s]", a.Scheduled.Status, a.Scheduled.Message)
			}
			verInfo := a.RunningVersion
			if a.Reason != "" {
				verInfo = a.Reason
			}
			fmt.Printf("  %s %-22s %-8s %-8s %-26s %s%s\n", mark, a.Address, a.Harness, a.State, a.Where, verInfo, schedNote)
		}
		fmt.Printf("\nRunning agents: %d total, %d on old harness binaries.\n", len(agents), stale)
		if stale > 0 {
			fmt.Println("Run `liv harnesses restart all-stale --detach` (waits for idle) or `--force` to restart immediately.")
		}
		return 0
	}

	if sub == "restart" {
		fs := flag.NewFlagSet("harnesses restart", flag.ContinueOnError)
		force := fs.Bool("force", false, "interrupt and restart immediately even if agent is working")
		detach := fs.Bool("detach", false, "schedule background idle-poller and return immediately")
		worker := fs.Bool("worker", false, "internal detached worker mode")
		cancelFlag := fs.Bool("cancel", false, "cancel scheduled restart(s) for <address|all>")
		poll := fs.Duration("poll", 3*time.Second, "poll interval while waiting for idle")
		timeout := fs.Duration("timeout", 30*time.Minute, "max time to wait for idle before giving up")
		jsonOut := fs.Bool("json", false, "output JSON")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		targets := fs.Args()
		if *cancelFlag {
			if len(targets) == 0 {
				targets = []string{"all"}
			}
			n := 0
			for _, addr := range targets {
				n += fleet.CancelScheduledRestart(addr)
			}
			if *jsonOut {
				b, _ := json.MarshalIndent(map[string]any{"canceled": n}, "", "  ")
				fmt.Println(string(b))
			} else {
				fmt.Printf("Canceled %d scheduled restart(s).\n", n)
			}
			return 0
		}
		if len(targets) == 0 {
			fmt.Fprintln(os.Stderr, "usage: liv harnesses restart [--force] [--detach] [--cancel] <address...|all-stale>")
			return 2
		}

		// Expand "all-stale" / "all" to current stale running agents
		var addrs []string
		seen := map[string]bool{}
		for _, a := range targets {
			if a == "all-stale" || a == "all" {
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				agents := fleet.CheckRunningAgents(ctx, nil)
				cancel()
				for _, ag := range agents {
					if (a == "all" || ag.Stale) && !seen[ag.Address] {
						seen[ag.Address] = true
						addrs = append(addrs, ag.Address)
					}
				}
			} else if !seen[a] {
				seen[a] = true
				addrs = append(addrs, a)
			}
		}
		if len(addrs) == 0 {
			if *jsonOut {
				fmt.Println(`{"restarts":[],"count":0}`)
			} else {
				fmt.Println("No stale running agents to restart.")
			}
			return 0
		}

		opts := fleet.RestartOptions{
			Force:        *force,
			PollInterval: *poll,
			Timeout:      *timeout,
		}
		if *detach && !*worker {
			var scheduled []*fleet.ScheduledRestart
			rc := 0
			for i, addr := range addrs {
				if i > 0 {
					time.Sleep(400 * time.Millisecond)
				}
				sr, err := fleet.SpawnDetachedRestart(addr, opts)
				if err != nil {
					fmt.Fprintf(os.Stderr, "liv harnesses restart %s: %v\n", addr, err)
					rc = 1
					continue
				}
				scheduled = append(scheduled, sr)
			}
			if *jsonOut {
				b, _ := json.MarshalIndent(map[string]any{"restarts": scheduled, "count": len(scheduled)}, "", "  ")
				fmt.Println(string(b))
			} else {
				for _, sr := range scheduled {
					fmt.Printf("  ↻ %-22s scheduled (%s, pid %d)\n", sr.Address, sr.Mode, sr.WorkerPID)
				}
			}
			return rc
		}

		// Synchronous / worker execution
		var results []*fleet.ScheduledRestart
		rc := 0
		for _, addr := range addrs {
			if !*worker {
				fleet.CancelScheduledRestart(addr)
			}
			ctx, cancel := context.WithTimeout(context.Background(), *timeout+2*time.Minute)
			sr, err := fleet.RestartAgent(ctx, addr, opts)
			cancel()
			if sr != nil {
				results = append(results, sr)
			}
			if err != nil {
				if !*jsonOut {
					fmt.Fprintf(os.Stderr, "  ✗ %-22s %v\n", addr, err)
				}
				rc = 1
			} else if !*jsonOut {
				fmt.Printf("  ✓ %-22s %s (%s)\n", sr.Address, sr.Message, sr.ResumeCmd)
			}
		}
		if *jsonOut {
			b, _ := json.MarshalIndent(map[string]any{"restarts": results, "count": len(results)}, "", "  ")
			fmt.Println(string(b))
		}
		return rc
	}

	fs := flag.NewFlagSet("harnesses "+sub, flag.ContinueOnError)
	targetID := fs.String("target", "", "filter to a single target id")
	jsonOut := fs.Bool("json", false, "output JSON")
	force := fs.Bool("force", false, "reinstall even when already at latest version (update only)")
	repoFlag := fs.String("repo", "", "path to livery repo")
	if err := fs.Parse(rest); err != nil {
		return 2
	}

	root, err := mustRepoRoot(*repoFlag)
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv harnesses:", err)
		return 1
	}
	repo, err := model.LoadRepo(root)
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv harnesses:", err)
		return 1
	}
	targets, err := selectTargets(repo, *targetID)
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv harnesses:", err)
		return 2
	}

	var explicit []string
	for _, raw := range fs.Args() {
		if raw == "all" {
			explicit = append(explicit, "claude", "codex", "agy", "opencode")
			continue
		}
		h := launcher.NormalizeHarnessName(raw)
		if !launcher.CanInstallHarness(h) {
			fmt.Fprintf(os.Stderr, "liv harnesses: unsupported harness %q\n", raw)
			return 2
		}
		explicit = append(explicit, h)
	}

	if sub == "status" {
		rep := fleet.CheckFleetHarnesses(repo, targets, explicit)
		if *jsonOut {
			b, _ := json.MarshalIndent(rep, "", "  ")
			fmt.Println(string(b))
			return 0
		}
		if len(rep.Latest) > 0 {
			var parts []string
			for _, k := range []string{"claude", "codex", "agy", "opencode"} {
				if v := rep.Latest[k]; v != "" {
					parts = append(parts, fmt.Sprintf("%s=%s", k, v))
				}
			}
			fmt.Printf("Upstream latest: %s\n\n", strings.Join(parts, "  "))
		}
		for _, tr := range rep.Targets {
			if !tr.Reachable {
				fmt.Printf("== %s (%s) — UNREACHABLE (%s)\n", tr.Target, tr.SSH, tr.Error)
				continue
			}
			fmt.Printf("== %s (%s)\n", tr.Target, tr.SSH)
			for _, hs := range tr.Harnesses {
				switch hs.Status {
				case "up_to_date":
					fmt.Printf("  ✓ %-10s %-12s (latest %s)\n", hs.Harness, hs.Installed, hs.Latest)
				case "outdated":
					fmt.Printf("  ↑ %-10s %-12s -> %s available\n", hs.Harness, hs.Installed, hs.Latest)
				case "missing":
					fmt.Printf("  ✗ %-10s missing      (latest %s)\n", hs.Harness, hs.Latest)
				default:
					fmt.Printf("  • %-10s %s\n", hs.Harness, hs.Installed)
				}
			}
		}
		fmt.Printf("\nSummary: %d reachable, %d outdated, %d missing", rep.ReachableTargets, rep.TotalOutdated, rep.TotalMissing)
		if rep.UnreachableTargets > 0 {
			fmt.Printf(", %d unreachable", rep.UnreachableTargets)
		}
		if rep.StaleAgentsCount > 0 {
			fmt.Printf(", %d stale running agent(s)", rep.StaleAgentsCount)
		}
		fmt.Println()
		if rep.StaleAgentsCount > 0 {
			fmt.Println("\nRunning agents on older harness binaries:")
			for _, a := range rep.RunningAgents {
				if !a.Stale && a.Scheduled == nil {
					continue
				}
				schedNote := ""
				if a.Scheduled != nil {
					schedNote = fmt.Sprintf("  [%s]", a.Scheduled.Status)
				}
				fmt.Printf("  ↻ %-22s %-8s %-8s %-26s %s%s\n", a.Address, a.Harness, a.State, a.Where, a.Reason, schedNote)
			}
			fmt.Println("Run `liv harnesses restart all-stale --detach` (waits for idle) or `--force` to restart immediately.")
		}
		if rep.ActionNeeded > 0 {
			fmt.Println("Run `liv update harnesses` (or `liv harnesses update`) to update all servers.")
		}
		return 0
	}

	// sub == "update"
	res := fleet.UpdateFleetHarnesses(repo, targets, explicit, *force)
	if *jsonOut {
		b, _ := json.MarshalIndent(res, "", "  ")
		fmt.Println(string(b))
		if res.FailedCount > 0 {
			return 1
		}
		return 0
	}
	if len(res.Actions) == 0 {
		fmt.Printf("All harnesses across %d reachable target(s) are already up to date.\n", res.After.ReachableTargets)
		return 0
	}
	for _, a := range res.Actions {
		if a.Action == "failed" {
			fmt.Fprintf(os.Stderr, "  ✗ %-22s %-10s FAILED: %s\n", a.Target, a.Harness, a.Error)
		} else if a.From != "" {
			fmt.Printf("  ✓ %-22s %-10s %s -> %s (%s)\n", a.Target, a.Harness, a.From, a.To, a.Binary)
		} else {
			fmt.Printf("  + %-22s %-10s installed %s (%s)\n", a.Target, a.Harness, a.To, a.Binary)
		}
	}
	fmt.Printf("\nUpdated %d harness(es) (%d failed).\n", res.UpdatedCount, res.FailedCount)
	if res.FailedCount > 0 {
		return 1
	}
	return 0
}

func cmdSkillshare(args []string) int {
	sub := "status"
	rest := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		switch args[0] {
		case "status", "ls", "list", "check":
			sub = "status"
			rest = args[1:]
		case "update", "upgrade":
			sub = "update"
			rest = args[1:]
		default:
			fmt.Fprintf(os.Stderr, "usage: liv skillshare [status|update] [--target <id>] [--force] [--no-mod] [--json]\n")
			return 2
		}
	}

	fs := flag.NewFlagSet("skillshare "+sub, flag.ContinueOnError)
	targetID := fs.String("target", "", "filter to a single target id")
	jsonOut := fs.Bool("json", false, "output JSON")
	force := fs.Bool("force", false, "reinstall even when already at latest version (update only)")
	noMod := fs.Bool("no-mod", false, "skip updating local Herdr skillshare mod (update only)")
	repoFlag := fs.String("repo", "", "path to livery repo")
	if err := fs.Parse(rest); err != nil {
		return 2
	}

	root, err := mustRepoRoot(*repoFlag)
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv skillshare:", err)
		return 1
	}
	repo, err := model.LoadRepo(root)
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv skillshare:", err)
		return 1
	}
	targets, err := selectTargets(repo, *targetID)
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv skillshare:", err)
		return 2
	}

	if sub == "status" {
		rep := fleet.CheckFleetSkillshare(repo, targets)
		if *jsonOut {
			b, _ := json.MarshalIndent(rep, "", "  ")
			fmt.Println(string(b))
			return 0
		}
		if rep.Latest != "" {
			fmt.Printf("Upstream latest: skillshare=%s\n\n", rep.Latest)
		}
		for _, ts := range rep.Targets {
			switch ts.Status {
			case "unreachable":
				fmt.Printf("  ? %-24s UNREACHABLE (%s)\n", ts.Target, ts.Error)
			case "up_to_date":
				fmt.Printf("  ✓ %-24s %-10s (latest %s)  %s\n", ts.Target, ts.Installed, ts.Latest, ts.Binary)
			case "outdated":
				fmt.Printf("  ↑ %-24s %-10s -> %s available  %s\n", ts.Target, ts.Installed, ts.Latest, ts.Binary)
			case "missing":
				fmt.Printf("  ✗ %-24s missing    (latest %s)\n", ts.Target, ts.Latest)
			default:
				fmt.Printf("  • %-24s %-10s %s\n", ts.Target, ts.Installed, ts.Binary)
			}
		}
		if rep.HerdrMod != nil && rep.HerdrMod.Installed {
			if rep.HerdrMod.Status == "outdated" {
				fmt.Printf("  ↑ %-24s %-10s -> %s available  %s\n", "herdr-mod:skillshare", rep.HerdrMod.Version, rep.HerdrMod.Latest, rep.HerdrMod.Dir)
			} else {
				fmt.Printf("  ✓ %-24s %-10s (latest %s)  %s\n", "herdr-mod:skillshare", rep.HerdrMod.Version, rep.HerdrMod.Latest, rep.HerdrMod.Dir)
			}
		}
		fmt.Printf("\nSummary: %d reachable, %d outdated, %d missing", rep.ReachableTargets, rep.TotalOutdated, rep.TotalMissing)
		if rep.UnreachableTargets > 0 {
			fmt.Printf(", %d unreachable", rep.UnreachableTargets)
		}
		fmt.Println()
		if rep.ActionNeeded > 0 {
			fmt.Println("Run `liv update skillshare` (or `liv skillshare update`) to update all reachable servers.")
		}
		return 0
	}

	// sub == "update"
	res := fleet.UpdateFleetSkillshare(repo, targets, fleet.SkillshareUpdateOptions{
		Force: *force,
		NoMod: *noMod,
	})
	if *jsonOut {
		b, _ := json.MarshalIndent(res, "", "  ")
		fmt.Println(string(b))
		if res.FailedCount > 0 {
			return 1
		}
		return 0
	}
	if len(res.Actions) == 0 {
		fmt.Printf("All skillshare instances across %d reachable target(s) are already up to date (v%s).\n", res.After.ReachableTargets, res.Latest)
		return 0
	}
	for _, a := range res.Actions {
		if a.Action == "failed" {
			fmt.Fprintf(os.Stderr, "  ✗ %-24s FAILED: %s\n", a.Target, a.Error)
		} else if a.From != "" {
			fmt.Printf("  ✓ %-24s %s -> %s (%s)\n", a.Target, a.From, a.To, a.Binary)
		} else {
			fmt.Printf("  + %-24s installed %s (%s)\n", a.Target, a.To, a.Binary)
		}
	}
	fmt.Printf("\nUpdated %d skillshare instance(s) (%d failed).\n", res.UpdatedCount, res.FailedCount)
	if res.FailedCount > 0 {
		return 1
	}
	return 0
}

func cmdUpdate(args []string) int {
	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help" || args[0] == "help") {
		fmt.Println("usage: liv update [skillshare|harnesses|all] [--target <id>] [--force] [--no-mod] [--json]")
		return 0
	}

	what := "all"
	rest := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		switch args[0] {
		case "all":
			what = "all"
			rest = args[1:]
		case "skillshare":
			return cmdSkillshare(append([]string{"update"}, args[1:]...))
		case "harnesses", "harness":
			return cmdHarnesses(append([]string{"update"}, args[1:]...))
		default:
			fmt.Fprintf(os.Stderr, "liv update: unknown target component %q\nusage: liv update [skillshare|harnesses|all] [--target <id>] [--force] [--no-mod] [--json]\n", args[0])
			return 2
		}
	}

	_ = what
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	targetID := fs.String("target", "", "filter to a single target id")
	jsonOut := fs.Bool("json", false, "output JSON")
	force := fs.Bool("force", false, "reinstall even when already at latest version")
	noMod := fs.Bool("no-mod", false, "skip updating local Herdr skillshare mod")
	repoFlag := fs.String("repo", "", "path to livery repo")
	if err := fs.Parse(rest); err != nil {
		return 2
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(os.Stderr, "liv update: unexpected arguments %v\nusage: liv update [skillshare|harnesses|all] [--target <id>] [--force] [--no-mod] [--json]\n", fs.Args())
		return 2
	}

	root, err := mustRepoRoot(*repoFlag)
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv update:", err)
		return 1
	}
	repo, err := model.LoadRepo(root)
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv update:", err)
		return 1
	}
	targets, err := selectTargets(repo, *targetID)
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv update:", err)
		return 2
	}

	hRes := fleet.UpdateFleetHarnesses(repo, targets, nil, *force)
	sRes := fleet.UpdateFleetSkillshare(repo, targets, fleet.SkillshareUpdateOptions{
		Force: *force,
		NoMod: *noMod,
	})

	totalUpdated := hRes.UpdatedCount + sRes.UpdatedCount
	totalFailed := hRes.FailedCount + sRes.FailedCount

	if *jsonOut {
		b, _ := json.MarshalIndent(map[string]any{
			"harnesses":     hRes,
			"skillshare":    sRes,
			"updated_count": totalUpdated,
			"failed_count":  totalFailed,
		}, "", "  ")
		fmt.Println(string(b))
		if totalFailed > 0 {
			return 1
		}
		return 0
	}

	fmt.Println("== Harnesses")
	if len(hRes.Actions) == 0 {
		fmt.Printf("  All harnesses across %d reachable target(s) are already up to date.\n", hRes.After.ReachableTargets)
	} else {
		for _, a := range hRes.Actions {
			if a.Action == "failed" {
				fmt.Fprintf(os.Stderr, "  ✗ %-22s %-10s FAILED: %s\n", a.Target, a.Harness, a.Error)
			} else if a.From != "" {
				fmt.Printf("  ✓ %-22s %-10s %s -> %s (%s)\n", a.Target, a.Harness, a.From, a.To, a.Binary)
			} else {
				fmt.Printf("  + %-22s %-10s installed %s (%s)\n", a.Target, a.Harness, a.To, a.Binary)
			}
		}
	}

	fmt.Println("\n== Skillshare")
	if len(sRes.Actions) == 0 {
		fmt.Printf("  All skillshare instances across %d reachable target(s) are already up to date (v%s).\n", sRes.After.ReachableTargets, sRes.Latest)
	} else {
		for _, a := range sRes.Actions {
			if a.Action == "failed" {
				fmt.Fprintf(os.Stderr, "  ✗ %-24s FAILED: %s\n", a.Target, a.Error)
			} else if a.From != "" {
				fmt.Printf("  ✓ %-24s %s -> %s (%s)\n", a.Target, a.From, a.To, a.Binary)
			} else {
				fmt.Printf("  + %-24s installed %s (%s)\n", a.Target, a.To, a.Binary)
			}
		}
	}

	fmt.Printf("\nSummary: updated %d item(s) (%d failed).\n", totalUpdated, totalFailed)
	if totalFailed > 0 {
		return 1
	}
	return 0
}

func splitCSV(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}
