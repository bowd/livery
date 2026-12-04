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

	// Direct harness launch: `liv <claude|codex|opencode|openclaw|agy> [--dry-run] [--role <r>] [profile] [args...]`
	// Accept `antigravity` as an alias for `agy`. Zero flag parsing after pre-flags/profile: trailing args pass verbatim.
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

	// Hidden internal plumbing
	case "_remote":
		return remote.RunAgentStdio()
	case "_secret-helper", "secret-helper":
		return cmdSecretHelper(rest)
	case "hook":
		return cmdHook(rest)

	// Identity & running agents
	case "id":
		return cmdID(rest)
	case "agent":
		return cmdAgent(rest)

	// Fleet control plane
	case "ui":
		return cmdUI(rest)
	case "plan":
		return cmdPlan(rest)
	case "sync":
		return cmdSync(rest)
	case "pull":
		return cmdPull(rest)
	case "check":
		return cmdCheck(rest)
	case "doctor":
		return cmdDoctor(rest)
	case "ctx":
		return cmdCtx(rest)
	case "source":
		return cmdSource(rest)

	// Resources, updates & companion apps
	case "profile":
		return cmdProfile(rest)
	case "secret":
		return cmdSecret(rest)
	case "env":
		return cmdEnv(rest)
	case "update":
		return cmdUpdate(rest)
	case "apps":
		return cmdApps(rest)

	default:
		fmt.Fprintf(os.Stderr, "liv: unknown command %q (run `liv --help`)\n", cmd)
		return 2
	}
}

func printUsage() {
	fmt.Print(`livery (liv) — declarative multi-host agent configuration & profile launcher

Launch a harness (forwards all trailing arguments verbatim):
  liv <harness> [--dry-run] [--role <r>] [profile] [args...]
                                      claude, codex, opencode, openclaw, agy
  liv <harness>                       list profiles for that harness

Identity & agents:
  liv id [whoami|verify|meta|docs|handoff]
                                      in-session verified identity, metadata, docs & handoffs
  liv agent [ls|restart]              list running Herdr agents & restart stale sessions

Fleet control plane (prefix with -c <ctx> to target any context):
  liv ui [--port 19400] [--no-open]   open the Livery Meta-UI
  liv plan [--target <id>] [--force]  preview changes across targets
  liv sync [--target <id>] [--force]  compile & push config + update livery-base
  liv pull [--status] [--target <id>] inspect target drift (--status) or pull host edits
  liv check [--audit] [--target <id>] validate repo config, or run skillshare security audit (--audit)
  liv doctor [--local|--fix]          fleet health check, fast local status (--local), or setup fixes (--fix)
  liv ctx [list|use|add|rm|show]      manage named control-plane contexts
  liv source [list|sync|promote]      manage & promote to upstream [sources.*]

Profiles, secrets, environments & updates:
  liv profile [list|show|login|new|edit|rm|group|blueprints]
  liv secret <set|rm|list|check|status|sync|import-t3>
  liv env <discover|probe|add|rm|bootstrap>
  liv update [all|harnesses|skillshare] [--check] [--local] [--target <id>]
  liv apps <status|herdr|t3|openclaw>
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
		fmt.Printf("Available %s profiles (usage: liv %s [--dry-run] [--role <r>] [profile] [args...]):\n", harness, harness)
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

	if launchOpts.DryRun {
		return printHarnessDryRun(harness, spec, launchOpts, passArgs, store)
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

func printHarnessDryRun(harness string, spec map[string]any, launchOpts harnessLaunchOpts, rest []string, store *secrets.Store) int {
	drv := launcher.Drivers[harness]
	var plan *launcher.LaunchPlan
	var err error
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
	writeCLIJSON(out)
	return 0
}

// --- Profile Inspection & Login (dispatched via `liv profile`) ----------------------------------

func cmdProfileList(args []string) int {
	fs := flag.NewFlagSet("profile list", flag.ContinueOnError)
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
		writeCLIJSON(rows)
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

func cmdProfileShow(args []string) int {
	profiles, store, err := loadProfilesAndStore()
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv:", err)
		return 1
	}
	spec, _, err := resolveProfileArgs(profiles, args)
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv profile show:", err)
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
	writeCLIJSON(out)
	return 0
}

func cmdProfileLogin(args []string) int {
	profiles, store, err := loadProfilesAndStore()
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv:", err)
		return 1
	}
	spec, _, err := resolveProfileArgs(profiles, args)
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv profile login:", err)
		return 2
	}
	if err := launcher.RunLogin(spec, store); err != nil {
		fmt.Fprintln(os.Stderr, "liv:", err)
		return 1
	}
	return 0
}

// --- Local & Fleet Secrets (`liv secret`) -------------------------------------------------------

func cmdSecretHelper(args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "usage: liv _secret-helper <ref>")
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
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Print(`usage: liv secret <command>

Local store:
  liv secret set [--stdin] <name>         store secret in Keychain / 0600 file
  liv secret rm <name>                    delete a managed secret
  liv secret list                         list managed secrets
  liv secret check <name-or-ref>          check whether a secret resolves locally
  liv secret import-t3 [--dry-run]        import API keys from T3 Code settings

Fleet parity & propagation:
  liv secret status [--target <id>]       check cross-host HMAC-SHA256 secret parity
  liv secret sync [--target <id>]         push required store: secrets to targets over SSH stdin
`)
		if len(args) == 0 {
			return 2
		}
		return 0
	}
	sub := args[0]
	rest := args[1:]

	if sub == "status" || sub == "sync" {
		return cmdSecretFleet(sub, rest)
	}

	store, err := secrets.NewStore()
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv:", err)
		return 1
	}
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
		fmt.Fprintf(os.Stderr, "liv secret: unknown subcommand %q (expected set, rm, list, check, status, sync, import-t3)\n", sub)
		return 2
	}
}

func cmdSecretFleet(sub string, rest []string) int {
	fs := flag.NewFlagSet("secret "+sub, flag.ContinueOnError)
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
				fmt.Fprintf(os.Stderr, "%s: secret sync failed: %s\n", t.ID, msg)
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
		return 2
	}
}

func cmdImportT3(store *secrets.Store, args []string) int {
	fs := flag.NewFlagSet("secret import-t3", flag.ContinueOnError)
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
	audit := fs.Bool("audit", false, "run stock skillshare security audit on skills")
	targetID := fs.String("target", "", "single target id (with --audit)")
	threshold := fs.String("threshold", "", "severity threshold: critical|high|medium|low (with --audit)")
	profile := fs.String("profile", "", "audit profile: default|strict|permissive (with --audit)")
	asJSON := fs.Bool("json", false, "output JSON (with --audit)")
	repoFlag := fs.String("repo", "", "path to livery repo")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	root, err := mustRepoRoot(*repoFlag)
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv:", err)
		return 1
	}
	if *audit {
		repo, err := model.LoadRepo(root)
		if err != nil {
			fmt.Fprintln(os.Stderr, "liv:", err)
			return 1
		}
		rep := skillshare.RunAudit(repo, *targetID, *threshold, *profile, "")
		if *asJSON {
			writeCLIJSON(rep)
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
	statusOnly := fs.Bool("status", false, "inspect local changes on environments vs livery-base without pulling")
	dryRun := fs.Bool("dry-run", false, "preview pull changes without writing to the repo")
	delExtra := fs.Bool("delete", false, "delete repo skills absent from the target (default: additive)")
	asJSON := fs.Bool("json", false, "output JSON (with --status)")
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

	if *statusOnly {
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
			writeCLIJSON(reps)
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

func cmdDoctor(args []string) int {
	fs := flag.NewFlagSet("doctor", flag.ContinueOnError)
	localOnly := fs.Bool("local", false, "fast local status summary (version, secrets backend, profiles, skillshare, Herdr mod)")
	fix := fs.Bool("fix", false, "run guided setup & health checklist and interactively fix pending items")
	asJSON := fs.Bool("json", false, "output JSON (with --local or --fix)")
	targetID := fs.String("target", "", "single target id")
	repoFlag := fs.String("repo", "", "path to livery repo")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if *localOnly {
		return runDoctorLocal(*asJSON)
	}
	if *fix {
		return runDoctorFix(*repoFlag, *asJSON, !*asJSON)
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

func runDoctorLocal(asJSON bool) int {
	profiles, store, err := loadProfilesAndStore()
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv:", err)
		return 1
	}
	rows := launcher.ListProfileRows(profiles, store, "")
	ssBin, ssVer := skillshare.LocalVersion("")
	hs := herdr.Status("")
	repoRoot, ctxName, _ := model.ResolveContextRepo(cliContextOverride, "")

	if asJSON {
		writeCLIJSON(map[string]any{
			"version":         version.Version,
			"secrets_backend": store.Backend,
			"profiles_loaded": len(rows),
			"skillshare_bin":  ssBin,
			"skillshare_ver":  ssVer,
			"herdr":           hs,
			"context":         ctxName,
			"repo_root":       repoRoot,
		})
		return 0
	}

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
	if repoRoot != "" {
		if ctxName != "" {
			fmt.Printf("  context         : %s\n", ctxName)
		}
		fmt.Printf("  repo root       : %s\n", repoRoot)
	}
	return 0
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

// --- Environment Discovery & Management (`liv env`) ---------------------------------------------

func cmdEnv(args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Fprintln(os.Stderr, "usage: liv env <discover|probe|add|rm|bootstrap>")
		if len(args) == 0 {
			return 2
		}
		return 0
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

	case "rm", "remove":
		fs := flag.NewFlagSet("env rm", flag.ContinueOnError)
		repoFlag := fs.String("repo", "", "path to livery repo")
		if err := fs.Parse(rest); err != nil || fs.NArg() != 1 {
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
		fmt.Fprintf(os.Stderr, "liv env: unknown subcommand %q (expected discover, probe, add, rm, bootstrap)\n", sub)
		return 2
	}
}

// --- Running Agents Lifecycle (`liv agent`) -----------------------------------------------------

func cmdAgent(args []string) int {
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
		fmt.Print(`usage: liv agent [ls|restart]

Commands:
  liv agent [ls] [--stale] [--json]
      list running Herdr agents across local & remote machines (--stale filters to outdated binaries)
  liv agent restart [--force] [--detach] [--cancel] [--poll 3s] [--timeout 30m] [--json] <address...|all-stale|all>
      restart running Herdr agents on updated harness binaries with exact session resume
`)
		return 0

	case "ls", "list":
		fs := flag.NewFlagSet("agent ls", flag.ContinueOnError)
		staleOnly := fs.Bool("stale", false, "only show agents running older harness binaries (or scheduled restarts)")
		jsonOut := fs.Bool("json", false, "output JSON")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		latest := fleet.FetchLatestHarnessVersions(ctx)
		agents := fleet.CheckRunningAgents(ctx, latest)
		if *jsonOut {
			if *staleOnly {
				filtered := make([]fleet.RunningAgent, 0)
				for _, a := range agents {
					if a.Stale || a.Scheduled != nil {
						filtered = append(filtered, a)
					}
				}
				agents = filtered
			}
			b, _ := json.MarshalIndent(agents, "", "  ")
			fmt.Println(string(b))
			return 0
		}
		stale := 0
		shown := 0
		for _, a := range agents {
			if a.Stale {
				stale++
			}
			if *staleOnly && !a.Stale && a.Scheduled == nil {
				continue
			}
			shown++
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
		if shown > 0 {
			fmt.Println()
		}
		fmt.Printf("Running agents: %d total, %d on old harness binaries.\n", len(agents), stale)
		if stale > 0 {
			fmt.Println("Run `liv agent restart all-stale --detach` (waits for idle) or `--force` to restart immediately.")
		}
		return 0

	case "restart":
		fs := flag.NewFlagSet("agent restart", flag.ContinueOnError)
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
			fmt.Fprintln(os.Stderr, "usage: liv agent restart [--force] [--detach] [--cancel] <address...|all-stale>")
			return 2
		}

		// Expand "all-stale" / "all" to current running agents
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
					fmt.Fprintf(os.Stderr, "liv agent restart %s: %v\n", addr, err)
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

	default:
		fmt.Fprintf(os.Stderr, "liv agent: unknown subcommand %q (expected ls, restart)\n", sub)
		return 2
	}
}

// --- Fleet Binary Updates (`liv update`) --------------------------------------------------------

func printUpdateUsage() {
	fmt.Print(`usage: liv update [all|harnesses|skillshare] [options] [harness...]

Check or update harness CLIs and skillshare across reachable servers:
  liv update [--check] [--target <id>] [--force] [--no-mod] [--json]
  liv update harnesses [--check] [--local] [--target <id>] [--force] [--json] [claude|codex|agy|opencode|all...]
  liv update skillshare [--check] [--target <id>] [--force] [--no-mod] [--json]
`)
}

func cmdUpdate(args []string) int {
	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help" || args[0] == "help") {
		printUpdateUsage()
		return 0
	}

	component := ""
	rest := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		switch args[0] {
		case "all", "skillshare":
			component = args[0]
			rest = args[1:]
		case "harnesses", "harness":
			component = "harnesses"
			rest = args[1:]
		default:
			fmt.Fprintf(os.Stderr, "liv update: unknown component %q (expected all, harnesses, skillshare)\n", args[0])
			return 2
		}
	}

	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	checkOnly := fs.Bool("check", false, "check status without installing or updating")
	localOnly := fs.Bool("local", false, "install/update harness CLIs locally only (no inventory required)")
	targetID := fs.String("target", "", "filter to a single target id")
	jsonOut := fs.Bool("json", false, "output JSON")
	force := fs.Bool("force", false, "reinstall even when already at latest version")
	noMod := fs.Bool("no-mod", false, "skip updating local Herdr skillshare mod")
	repoFlag := fs.String("repo", "", "path to livery repo")
	if err := fs.Parse(rest); err != nil {
		return 2
	}

	pos := fs.Args()
	if component == "" && len(pos) > 0 {
		switch pos[0] {
		case "all", "skillshare":
			component = pos[0]
			pos = pos[1:]
		case "harnesses", "harness":
			component = "harnesses"
			pos = pos[1:]
		default:
			fmt.Fprintf(os.Stderr, "liv update: unknown component %q (expected all, harnesses, skillshare)\n", pos[0])
			return 2
		}
	}
	if component == "" {
		component = "all"
	}

	if component != "harnesses" && len(pos) > 0 {
		fmt.Fprintf(os.Stderr, "liv update %s: unexpected arguments %v\n", component, pos)
		return 2
	}

	var explicitHarnesses []string
	for _, raw := range pos {
		if raw == "all" {
			explicitHarnesses = append(explicitHarnesses, "claude", "codex", "agy", "opencode")
			continue
		}
		h := launcher.NormalizeHarnessName(raw)
		if !launcher.CanInstallHarness(h) {
			fmt.Fprintf(os.Stderr, "liv update harnesses: unsupported harness %q (supported: agy, claude, codex, opencode, openclaw, all)\n", raw)
			return 2
		}
		explicitHarnesses = append(explicitHarnesses, h)
	}

	// Local-only harness install/update mode (`liv update harnesses --local [claude codex...]`)
	if *localOnly {
		if component != "harnesses" {
			fmt.Fprintln(os.Stderr, "liv update: --local is supported for `liv update harnesses --local [harness...]`")
			return 2
		}
		if len(explicitHarnesses) == 0 {
			for _, h := range []string{"claude", "codex", "agy", "opencode"} {
				if _, err := launcher.ResolveBinary(h, nil); err == nil {
					explicitHarnesses = append(explicitHarnesses, h)
				}
			}
			if len(explicitHarnesses) == 0 {
				explicitHarnesses = []string{"claude", "codex", "agy", "opencode"}
			}
		}
		rc := 0
		seen := map[string]bool{}
		for _, h := range explicitHarnesses {
			if seen[h] {
				continue
			}
			seen[h] = true
			res, ierr := launcher.InstallHarnessLocal(h, launcher.BinDir(), os.Stderr, *force)
			if ierr != nil {
				fmt.Fprintf(os.Stderr, "liv update harnesses --local %s: %v\n", h, ierr)
				rc = 1
				continue
			}
			fmt.Printf("%-10s [%-9s] %s (%s)\n", res.Harness, res.Status, res.Bin, res.Version)
		}
		return rc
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

	switch component {
	case "harnesses":
		if *checkOnly {
			rep := fleet.CheckFleetHarnesses(repo, targets, explicitHarnesses)
			if *jsonOut {
				b, _ := json.MarshalIndent(rep, "", "  ")
				fmt.Println(string(b))
				return 0
			}
			printHarnessesReport(rep)
			return 0
		}
		res := fleet.UpdateFleetHarnesses(repo, targets, explicitHarnesses, *force)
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
			printHarnessUpdateAction(a)
		}
		fmt.Printf("\nUpdated %d harness(es) (%d failed).\n", res.UpdatedCount, res.FailedCount)
		if res.FailedCount > 0 {
			return 1
		}
		return 0

	case "skillshare":
		if *checkOnly {
			rep := fleet.CheckFleetSkillshare(repo, targets)
			if *jsonOut {
				b, _ := json.MarshalIndent(rep, "", "  ")
				fmt.Println(string(b))
				return 0
			}
			printSkillshareReport(rep)
			return 0
		}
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
			printSkillshareUpdateAction(a)
		}
		fmt.Printf("\nUpdated %d skillshare instance(s) (%d failed).\n", res.UpdatedCount, res.FailedCount)
		if res.FailedCount > 0 {
			return 1
		}
		return 0

	default: // "all"
		if *checkOnly {
			hRep := fleet.CheckFleetHarnesses(repo, targets, nil)
			sRep := fleet.CheckFleetSkillshare(repo, targets)
			if *jsonOut {
				b, _ := json.MarshalIndent(map[string]any{
					"harnesses":     hRep,
					"skillshare":    sRep,
					"action_needed": hRep.ActionNeeded + sRep.ActionNeeded,
				}, "", "  ")
				fmt.Println(string(b))
				return 0
			}
			fmt.Println("== Harnesses")
			printHarnessesReport(hRep)
			fmt.Println("\n== Skillshare")
			printSkillshareReport(sRep)
			return 0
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
				printHarnessUpdateAction(a)
			}
		}

		fmt.Println("\n== Skillshare")
		if len(sRes.Actions) == 0 {
			fmt.Printf("  All skillshare instances across %d reachable target(s) are already up to date (v%s).\n", sRes.After.ReachableTargets, sRes.Latest)
		} else {
			for _, a := range sRes.Actions {
				printSkillshareUpdateAction(a)
			}
		}

		fmt.Printf("\nSummary: updated %d item(s) (%d failed).\n", totalUpdated, totalFailed)
		if totalFailed > 0 {
			return 1
		}
		return 0
	}
}

func printHarnessesReport(rep fleet.FleetHarnessReport) {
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
		fmt.Println("Run `liv agent restart all-stale --detach` (waits for idle) or `--force` to restart immediately.")
	}
	if rep.ActionNeeded > 0 {
		fmt.Println("Run `liv update harnesses` to update all servers.")
	}
}

func printHarnessUpdateAction(a fleet.HarnessUpdateAction) {
	if a.Action == "failed" {
		fmt.Fprintf(os.Stderr, "  ✗ %-22s %-10s FAILED: %s\n", a.Target, a.Harness, a.Error)
	} else if a.From != "" {
		fmt.Printf("  ✓ %-22s %-10s %s -> %s (%s)\n", a.Target, a.Harness, a.From, a.To, a.Binary)
	} else {
		fmt.Printf("  + %-22s %-10s installed %s (%s)\n", a.Target, a.Harness, a.To, a.Binary)
	}
}

func printSkillshareReport(rep fleet.FleetSkillshareReport) {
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
		fmt.Println("Run `liv update skillshare` to update all reachable servers.")
	}
}

func printSkillshareUpdateAction(a fleet.SkillshareUpdateAction) {
	if a.Action == "failed" {
		fmt.Fprintf(os.Stderr, "  ✗ %-24s FAILED: %s\n", a.Target, a.Error)
	} else if a.From != "" {
		fmt.Printf("  ✓ %-24s %s -> %s (%s)\n", a.Target, a.From, a.To, a.Binary)
	} else {
		fmt.Printf("  + %-24s installed %s (%s)\n", a.Target, a.To, a.Binary)
	}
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
