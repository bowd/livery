package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/bowd/livery/internal/agent"
	"github.com/bowd/livery/internal/fleet"
	"github.com/bowd/livery/internal/identity"
	"github.com/bowd/livery/internal/launcher"
	"github.com/bowd/livery/internal/model"
	"github.com/bowd/livery/internal/secrets"
)

type multiStringFlag []string

func (m *multiStringFlag) String() string { return strings.Join(*m, ",") }
func (m *multiStringFlag) Set(v string) error {
	*m = append(*m, v)
	return nil
}

func splitDashDash(args []string) (before, after []string) {
	for i, a := range args {
		if a == "--" {
			return args[:i], args[i+1:]
		}
	}
	return args, nil
}

func parseRoleFlags(vals []string) []string {
	var out []string
	seen := map[string]bool{}
	for _, raw := range vals {
		for _, tok := range strings.Split(raw, ",") {
			tok = strings.TrimSpace(tok)
			if tok != "" && !seen[tok] {
				seen[tok] = true
				out = append(out, tok)
			}
		}
	}
	return out
}

func parseMetaPairs(vals []string) (map[string]any, error) {
	if len(vals) == 0 {
		return nil, nil
	}
	out := map[string]any{}
	for _, kv := range vals {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || strings.TrimSpace(k) == "" {
			return nil, fmt.Errorf("invalid --meta %q (expected key=value)", kv)
		}
		k = strings.TrimSpace(k)
		if err := identity.ValidateMetaKey(k); err != nil {
			return nil, err
		}
		if err := identity.ValidateMetaValue(k, v); err != nil {
			return nil, err
		}
		out[k] = v
	}
	return out, nil
}

func newAgentManager() *agent.Manager {
	sec, _ := secrets.NewStore()
	return agent.NewManager(optionalRepoRoot(), identity.NewStore(""), sec)
}

func printAgentUsage() {
	fmt.Print(`usage: liv agent <subcommand> [options]
       liv <name> [status|deploy|pause|resume|reload|attach|migrate|show|edit|rm] [options]

Persistent agents (work in any terminal; --bg / attach use Herdr when installed):
  liv agent define <name> --harness <h> [--profile <p>] [--role <r>...] [--cwd <dir>] [--target <t>] [--meta k=v...] [--arg <a>...] [--doc <p>...]
  liv agent show <name> [--json]
  liv agent edit <name> [flags]
  liv agent rm <name> [--purge-state]
  liv agent status <name> [--json]
  liv agent deploy <name> [--bg] [--attach] [--fresh] [-- <args...>]
  liv agent pause <name> [--wait-idle] [--force]
  liv agent resume <name> [--bg] [--attach] [--session <sid>] [-- <args...>]
  liv agent reload <name> [--wait-idle] [--force] [--attach]
  liv agent attach <name>
  liv agent migrate <name> [--handoff <path|->] [--harness <h>] [--profile <p>] [--bg] [--attach] [--no-start]
  liv agent adopt <session-id|herdr-addr> --as <name> [--harness <h>] [--profile <p>] [--cwd <dir>] [--role <r>...] [--resume|--attach]

Running agents & binary updates:
  liv agent [ls] [--stale] [--defined] [--json]
      list running agents & declared persistent agents (--defined skips Herdr)
  liv agent restart [--force] [--detach] [--cancel] [--poll 3s] [--timeout 30m] [--json] <address...|all-stale|all>
      restart running Herdr agents on updated harness binaries with exact session resume
`)
}

// cmdNamedAgent handles top-level shortcuts like `liv tally` and `liv tally pause|resume|migrate|status`.
func cmdNamedAgent(name string, args []string) int {
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		verb := args[0]
		rest := args[1:]
		switch verb {
		case "status", "deploy", "pause", "resume", "reload", "attach", "migrate", "show", "edit", "rm", "delete":
			return cmdAgent(append([]string{verb, name}, rest...))
		}
	}
	before, extra := splitDashDash(args)
	fs := flag.NewFlagSet("liv "+name, flag.ContinueOnError)
	bg := fs.Bool("bg", false, "run detached in Herdr background terminal")
	attach := fs.Bool("attach", false, "attach after background spawn")
	fresh := fs.Bool("fresh", false, "start a brand-new session instead of resuming")
	dryRun := fs.Bool("dry-run", false, "print resolved launch plan without executing")
	if err := fs.Parse(reorderFlagsFirst(before, map[string]bool{"bg": true, "attach": true, "fresh": true, "dry-run": true})); err != nil {
		return 2
	}
	extra = append(fs.Args(), extra...)
	mgr := newAgentManager()
	if *dryRun {
		return printAgentExecDryRun(mgr, name, agent.ExecOptions{Fresh: *fresh, ExtraArgs: extra})
	}
	ctx := context.Background()
	if err := mgr.SmartConnect(ctx, name, agent.LaunchOptions{
		Background: *bg,
		Attach:     *attach,
		Fresh:      *fresh,
		ExtraArgs:  extra,
	}); err != nil {
		fmt.Fprintln(os.Stderr, "liv "+name+":", err)
		return 1
	}
	return 0
}

// cmdInternalAgent handles hidden internal plumbing (`liv _agent exec|status`).
func cmdInternalAgent(args []string) int {
	if len(args) == 0 {
		fmt.Fprintln(os.Stderr, "usage: liv _agent <exec|status> <name> [options]")
		return 2
	}
	sub := args[0]
	rest := args[1:]
	switch sub {
	case "exec":
		before, extra := splitDashDash(rest)
		fs := flag.NewFlagSet("_agent exec", flag.ContinueOnError)
		resumeSID := fs.String("resume", "", "explicit session ID to resume")
		fresh := fs.Bool("fresh", false, "start a fresh session")
		harnessOv := fs.String("harness", "", "harness override")
		profileOv := fs.String("profile", "", "profile override")
		dryRun := fs.Bool("dry-run", false, "print resolved launch plan")
		if err := fs.Parse(reorderFlagsFirst(before, map[string]bool{"fresh": true, "dry-run": true})); err != nil {
			return 2
		}
		pos := fs.Args()
		if len(pos) == 0 {
			fmt.Fprintln(os.Stderr, "usage: liv _agent exec <name> [--resume <sid>] [--fresh] [-- <args...>]")
			return 2
		}
		name := pos[0]
		extra = append(pos[1:], extra...)
		mgr := newAgentManager()
		opts := agent.ExecOptions{
			ResumeSessionID: *resumeSID,
			Fresh:           *fresh,
			HarnessOverride: *harnessOv,
			ProfileOverride: *profileOv,
			ExtraArgs:       extra,
		}
		if *dryRun {
			return printAgentExecDryRun(mgr, name, opts)
		}
		if err := mgr.Exec(name, opts); err != nil {
			fmt.Fprintln(os.Stderr, "liv _agent exec:", err)
			return 1
		}
		return 0

	case "status":
		return cmdAgentStatus(rest)

	default:
		fmt.Fprintf(os.Stderr, "liv _agent: unknown subcommand %q\n", sub)
		return 2
	}
}

func printAgentExecDryRun(mgr *agent.Manager, name string, opts agent.ExecOptions) int {
	opts.DryRun = true
	prep, err := mgr.PrepareExec(name, opts)
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv:", err)
		return 1
	}
	drv := launcher.Drivers[prep.Harness]
	var plan *launcher.LaunchPlan
	if prep.ProfileSpec != nil && drv != nil {
		plan, err = drv.BuildPlan(prep.ProfileSpec, prep.PassArgs, launcher.EnvMap(), true)
		if err != nil {
			fmt.Fprintln(os.Stderr, "liv:", err)
			return 1
		}
	} else {
		bin := prep.Harness
		if drv != nil {
			bin = launcher.TryResolveBinary(drv.DefaultBinary(), launcher.EnvMap())
		}
		plan = &launcher.LaunchPlan{
			Harness: prep.Harness,
			Binary:  bin,
			Argv:    append([]string{bin}, prep.PassArgs...),
			EnvSet:  map[string]string{},
		}
	}
	previewRec := &identity.Record{
		ID:       "liv_<preview>",
		Kind:     "persistent",
		Agent:    prep.Spec.Name,
		Roles:    prep.Spec.Roles,
		Harness:  prep.Harness,
		Profile:  prep.ResolvedProfile,
		CWD:      prep.CWD,
		DocPaths: prep.Spec.DocPaths,
		Meta:     prep.Spec.Meta,
	}
	writeCLIJSON(map[string]any{
		"agent":             prep.Spec.Name,
		"harness":           prep.Harness,
		"profile":           prep.ResolvedProfile,
		"cwd":               prep.CWD,
		"resume_session_id": prep.ResumeSessionID,
		"binary":            plan.Binary,
		"argv":              plan.Argv,
		"env_set":           plan.EnvSet,
		"docs":              identity.DiscoverDocs(previewRec, prep.CWD, mgr.RepoRoot),
	})
	return 0
}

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
		printAgentUsage()
		return 0
	case "ls", "list":
		return cmdAgentList(rest)
	case "_refresh":
		unlock := fleet.TryAcquireAgentRefreshLock()
		if unlock == nil {
			return 0
		}
		defer unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = fleet.CheckRunningAgentsWithOptions(ctx, nil, fleet.CheckAgentsOptions{
			IncludeResumeInfo: false,
			UseProbeCache:     false,
		})
		return 0
	case "define", "new":
		return cmdAgentDefine(rest, false)
	case "edit":
		return cmdAgentDefine(rest, true)
	case "show":
		return cmdAgentShow(rest)
	case "rm", "delete":
		return cmdAgentRm(rest)
	case "status":
		return cmdAgentStatus(rest)
	case "deploy":
		return cmdAgentDeploy(rest)
	case "pause":
		return cmdAgentPause(rest)
	case "resume":
		return cmdAgentResume(rest)
	case "reload":
		return cmdAgentReload(rest)
	case "attach":
		return cmdAgentAttach(rest)
	case "migrate":
		return cmdAgentMigrate(rest)
	case "adopt", "migrate-in":
		return cmdAgentAdopt(rest)
	case "restart":
		return cmdAgentRestart(rest)
	default:
		// Allow `liv agent <name> [verb]` as an alias for `liv <name> [verb]` when <name> is a known agent
		if _, ok := model.FindAgentSpec(optionalRepoRoot(), sub); ok {
			return cmdNamedAgent(sub, rest)
		}
		fmt.Fprintf(os.Stderr, "liv agent: unknown subcommand %q (run `liv agent --help`)\n", sub)
		return 2
	}
}

func cmdAgentList(rest []string) int {
	fs := flag.NewFlagSet("agent ls", flag.ContinueOnError)
	staleOnly := fs.Bool("stale", false, "only show agents running older harness binaries (or scheduled restarts)")
	definedOnly := fs.Bool("defined", false, "only show declared persistent agents (`agents/*.toml`), without querying Herdr")
	jsonOut := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(rest); err != nil {
		return 2
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if *definedOnly {
		mgr := newAgentManager()
		statuses, err := mgr.ListStatuses(ctx)
		if err != nil {
			fmt.Fprintln(os.Stderr, "liv agent ls --defined:", err)
			return 1
		}
		if *jsonOut {
			writeCLIJSON(statuses)
			return 0
		}
		if len(statuses) == 0 {
			fmt.Println("No persistent agents defined. Run `liv agent define <name> --harness claude` to create one.")
			return 0
		}
		printPersistentAgentTable(statuses)
		return 0
	}

	agents := fleet.CheckRunningAgentsWithOptions(ctx, nil, fleet.CheckAgentsOptions{
		IncludeResumeInfo: *jsonOut,
		UseProbeCache:     !*staleOnly && !*jsonOut,
		CacheRefreshTTL:   15 * time.Second,
		OnStaleCache:      fleet.SpawnDetachedAgentRefresh,
	})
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

	// Fast local read (<0.5ms): if persistent agents exist and not filtering `--stale`, list them too.
	if !*staleOnly {
		mgr := newAgentManager()
		if statuses, err := mgr.ListStatuses(ctx); err == nil && len(statuses) > 0 {
			fmt.Println("\nPersistent agents:")
			printPersistentAgentTable(statuses)
		}
	}
	return 0
}

func printPersistentAgentTable(statuses []*agent.AgentStatus) {
	for _, st := range statuses {
		mark := "○"
		switch st.LiveState {
		case "running":
			mark = "●"
		case "paused":
			mark = "◐"
		}
		hp := st.Harness
		if st.Profile != "" {
			hp += "/" + st.Profile
		}
		roles := strings.Join(st.Roles, ",")
		if roles == "" {
			roles = "-"
		}
		extra := st.CWD
		if st.ActiveSessionID != "" {
			short := st.ActiveSessionID
			if len(short) > 8 {
				short = short[:8]
			}
			extra = fmt.Sprintf("sid:%s  %s", short, extra)
		}
		fmt.Printf("  %s %-16s %-8s %-14s %-18s %s\n", mark, st.Name, st.LiveState, hp, roles, extra)
	}
}

func cmdAgentDefine(rest []string, isEdit bool) int {
	verb := "define"
	if isEdit {
		verb = "edit"
	}
	fs := flag.NewFlagSet("agent "+verb, flag.ContinueOnError)
	harness := fs.String("harness", "", "harness (claude|codex|agy|opencode)")
	profile := fs.String("profile", "", "launcher profile name")
	cwd := fs.String("cwd", "", "working directory")
	target := fs.String("target", "", "target id from inventory.toml (optional)")
	desc := fs.String("desc", "", "short description")
	var roles multiStringFlag
	var metas multiStringFlag
	var extraArgs multiStringFlag
	var docPaths multiStringFlag
	fs.Var(&roles, "role", "role name (repeatable or comma-separated)")
	fs.Var(&roles, "r", "role name shorthand")
	fs.Var(&metas, "meta", "default metadata key=value (repeatable)")
	fs.Var(&extraArgs, "arg", "extra harness CLI arg (repeatable)")
	fs.Var(&docPaths, "doc", "explicit markdown doc path (repeatable)")
	clearRoles := fs.Bool("clear-roles", false, "clear existing roles (edit mode)")
	clearArgs := fs.Bool("clear-args", false, "clear existing args (edit mode)")
	jsonOut := fs.Bool("json", false, "output JSON")

	boolFlags := map[string]bool{"clear-roles": true, "clear-args": true, "json": true}
	if err := fs.Parse(reorderFlagsFirst(rest, boolFlags)); err != nil {
		return 2
	}
	pos := fs.Args()
	if len(pos) != 1 {
		fmt.Fprintf(os.Stderr, "usage: liv agent %s <name> --harness <claude|codex|agy|opencode> [options]\n", verb)
		return 2
	}
	name := strings.TrimSpace(pos[0])
	if err := model.ValidateAgentName(name); err != nil {
		fmt.Fprintln(os.Stderr, "liv agent:", err)
		return 2
	}
	repoRoot := optionalRepoRoot()
	var spec *model.AgentSpec
	if isEdit {
		existing, ok := model.FindAgentSpec(repoRoot, name)
		if !ok || existing == nil {
			fmt.Fprintf(os.Stderr, "liv agent edit: unknown agent %q\n", name)
			return 1
		}
		spec = existing
	} else {
		if existing, ok := model.FindAgentSpec(repoRoot, name); ok && existing != nil {
			fmt.Fprintf(os.Stderr, "liv agent define: agent %q already exists at %s (use `liv agent edit %s`)\n", name, existing.Path, name)
			return 1
		}
		spec = &model.AgentSpec{Name: name, Meta: map[string]any{}}
	}

	if *harness != "" {
		spec.Harness = launcher.NormalizeHarnessName(*harness)
	}
	if spec.Harness == "" {
		fmt.Fprintln(os.Stderr, "liv agent define: --harness is required (claude|codex|agy|opencode)")
		return 2
	}
	if *profile != "" {
		spec.Profile = strings.TrimSpace(*profile)
	}
	if *cwd != "" {
		spec.CWD = strings.TrimSpace(*cwd)
	} else if !isEdit && spec.CWD == "" {
		if wd, err := os.Getwd(); err == nil {
			spec.CWD = wd
		}
	}
	if *target != "" {
		spec.Target = strings.TrimSpace(*target)
	}
	if *desc != "" {
		spec.Description = strings.TrimSpace(*desc)
	}
	if *clearRoles {
		spec.Roles = nil
	}
	if len(roles) > 0 {
		spec.Roles = parseRoleFlags(roles)
	}
	if *clearArgs {
		spec.Args = nil
	}
	if len(extraArgs) > 0 {
		spec.Args = append([]string(nil), extraArgs...)
	}
	if len(docPaths) > 0 {
		spec.DocPaths = append([]string(nil), docPaths...)
	}
	if len(metas) > 0 {
		parsedMeta, err := parseMetaPairs(metas)
		if err != nil {
			fmt.Fprintln(os.Stderr, "liv agent:", err)
			return 2
		}
		if spec.Meta == nil {
			spec.Meta = map[string]any{}
		}
		for k, v := range parsedMeta {
			spec.Meta[k] = v
		}
	}

	outPath, err := model.WriteAgentSpec(repoRoot, spec)
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv agent:", err)
		return 1
	}
	if *jsonOut {
		writeCLIJSON(spec)
		return 0
	}
	action := "Defined"
	if isEdit {
		action = "Updated"
	}
	fmt.Printf("%s persistent agent %q -> %s\n", action, spec.Name, outPath)
	fmt.Printf("Run `liv %s` to start/connect in this terminal (or `liv %s --bg` in Herdr).\n", spec.Name, spec.Name)
	return 0
}

func cmdAgentShow(rest []string) int {
	fs := flag.NewFlagSet("agent show", flag.ContinueOnError)
	jsonOut := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(reorderFlagsFirst(rest, map[string]bool{"json": true})); err != nil {
		return 2
	}
	if len(fs.Args()) != 1 {
		fmt.Fprintln(os.Stderr, "usage: liv agent show <name> [--json]")
		return 2
	}
	name := fs.Args()[0]
	spec, ok := model.FindAgentSpec(optionalRepoRoot(), name)
	if !ok || spec == nil {
		fmt.Fprintf(os.Stderr, "liv agent show: unknown agent %q\n", name)
		return 1
	}
	if *jsonOut {
		writeCLIJSON(spec)
		return 0
	}
	fmt.Print(model.FormatAgentSpecTOML(spec))
	return 0
}

func cmdAgentRm(rest []string) int {
	fs := flag.NewFlagSet("agent rm", flag.ContinueOnError)
	purge := fs.Bool("purge-state", false, "also delete runtime state (`~/.local/state/livery/agents/<name>.json`)")
	if err := fs.Parse(reorderFlagsFirst(rest, map[string]bool{"purge-state": true})); err != nil {
		return 2
	}
	if len(fs.Args()) != 1 {
		fmt.Fprintln(os.Stderr, "usage: liv agent rm <name> [--purge-state]")
		return 2
	}
	name := fs.Args()[0]
	p, err := model.RemoveAgentSpec(optionalRepoRoot(), name)
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv agent rm:", err)
		return 1
	}
	if *purge {
		_ = identity.NewStore("").DeleteAgentState(name)
	}
	fmt.Printf("Removed agent %q (%s)\n", name, p)
	return 0
}

func cmdAgentStatus(rest []string) int {
	fs := flag.NewFlagSet("agent status", flag.ContinueOnError)
	jsonOut := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(reorderFlagsFirst(rest, map[string]bool{"json": true})); err != nil {
		return 2
	}
	if len(fs.Args()) != 1 {
		fmt.Fprintln(os.Stderr, "usage: liv agent status <name> [--json]")
		return 2
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	st, err := newAgentManager().Status(ctx, fs.Args()[0])
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv agent status:", err)
		return 1
	}
	if *jsonOut {
		writeCLIJSON(st)
		return 0
	}
	fmt.Printf("Agent:      %s\n", st.Name)
	if st.Description != "" {
		fmt.Printf("Desc:       %s\n", st.Description)
	}
	fmt.Printf("State:      %s", st.LiveState)
	if st.Runtime != "" {
		fmt.Printf(" (runtime=%s", st.Runtime)
		if st.Handle != "" {
			fmt.Printf(", handle=%s", st.Handle)
		}
		if st.PID > 0 {
			fmt.Printf(", pid=%d", st.PID)
		}
		fmt.Print(")")
	}
	fmt.Println()
	fmt.Printf("Harness:    %s", st.Harness)
	if st.Profile != "" {
		fmt.Printf("/%s", st.Profile)
	}
	fmt.Println()
	if st.Target != "" {
		fmt.Printf("Target:     %s\n", st.Target)
	}
	if st.CWD != "" {
		fmt.Printf("CWD:        %s\n", st.CWD)
	}
	if len(st.Roles) > 0 {
		fmt.Printf("Roles:      %s\n", strings.Join(st.Roles, ", "))
	}
	if st.ActiveIdentityID != "" {
		fmt.Printf("Identity:   %s\n", st.ActiveIdentityID)
	}
	if st.ActiveSessionID != "" {
		fmt.Printf("Session ID: %s\n", st.ActiveSessionID)
	}
	if st.PendingHandoff != "" {
		fmt.Printf("Handoff:    %s (pending)\n", st.PendingHandoff)
	}
	fmt.Printf("History:    %d archived session(s)\n", st.SessionCount)
	if len(st.Meta) > 0 {
		b, _ := json.Marshal(st.Meta)
		fmt.Printf("Meta:       %s\n", string(b))
	}
	return 0
}

func cmdAgentDeploy(rest []string) int {
	before, extra := splitDashDash(rest)
	fs := flag.NewFlagSet("agent deploy", flag.ContinueOnError)
	bg := fs.Bool("bg", false, "spawn detached in Herdr background terminal")
	attach := fs.Bool("attach", false, "attach after background spawn")
	fresh := fs.Bool("fresh", false, "start fresh session even if paused session exists")
	dryRun := fs.Bool("dry-run", false, "print resolved launch plan without executing")
	if err := fs.Parse(reorderFlagsFirst(before, map[string]bool{"bg": true, "attach": true, "fresh": true, "dry-run": true})); err != nil {
		return 2
	}
	pos := fs.Args()
	if len(pos) == 0 {
		fmt.Fprintln(os.Stderr, "usage: liv agent deploy <name> [--bg] [--attach] [--fresh] [-- <args...>]")
		return 2
	}
	name := pos[0]
	extra = append(pos[1:], extra...)
	mgr := newAgentManager()
	if *dryRun {
		return printAgentExecDryRun(mgr, name, agent.ExecOptions{Fresh: *fresh, ExtraArgs: extra})
	}
	handle, err := mgr.Deploy(context.Background(), name, agent.LaunchOptions{
		Background: *bg,
		Attach:     *attach,
		Fresh:      *fresh,
		ExtraArgs:  extra,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv agent deploy:", err)
		return 1
	}
	if handle != "" && !*attach {
		fmt.Printf("Deployed %q in background (%s). Run `liv %s attach` to connect.\n", name, handle, name)
	}
	return 0
}

func cmdAgentPause(rest []string) int {
	fs := flag.NewFlagSet("agent pause", flag.ContinueOnError)
	waitIdle := fs.Bool("wait-idle", false, "wait until agent finishes current turn before pausing (Herdr)")
	force := fs.Bool("force", false, "interrupt immediately even if working")
	poll := fs.Duration("poll", 2*time.Second, "poll interval while waiting for idle")
	timeout := fs.Duration("timeout", 15*time.Minute, "max time to wait for idle")
	jsonOut := fs.Bool("json", false, "output JSON")
	boolFlags := map[string]bool{"wait-idle": true, "force": true, "json": true}
	if err := fs.Parse(reorderFlagsFirst(rest, boolFlags)); err != nil {
		return 2
	}
	if len(fs.Args()) != 1 {
		fmt.Fprintln(os.Stderr, "usage: liv agent pause <name> [--wait-idle] [--force]")
		return 2
	}
	name := fs.Args()[0]
	ctx, cancel := context.WithTimeout(context.Background(), *timeout+time.Minute)
	defer cancel()
	st, err := newAgentManager().Pause(ctx, name, agent.LaunchOptions{
		WaitIdle:     *waitIdle,
		Force:        *force,
		PollInterval: *poll,
		Timeout:      *timeout,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv agent pause:", err)
		return 1
	}
	if *jsonOut {
		writeCLIJSON(st)
		return 0
	}
	if st.ActiveSessionID != "" {
		fmt.Printf("Paused %q (session_id=%s). Resume anytime with `liv %s`.\n", st.Name, st.ActiveSessionID, st.Name)
	} else {
		fmt.Printf("Stopped %q (state=%s).\n", st.Name, st.LiveState)
	}
	return 0
}

func cmdAgentResume(rest []string) int {
	before, extra := splitDashDash(rest)
	fs := flag.NewFlagSet("agent resume", flag.ContinueOnError)
	bg := fs.Bool("bg", false, "resume in background Herdr terminal")
	attach := fs.Bool("attach", false, "attach after background resume")
	sid := fs.String("session", "", "explicit session ID to resume")
	if err := fs.Parse(reorderFlagsFirst(before, map[string]bool{"bg": true, "attach": true})); err != nil {
		return 2
	}
	pos := fs.Args()
	if len(pos) == 0 {
		fmt.Fprintln(os.Stderr, "usage: liv agent resume <name> [--bg] [--attach] [--session <sid>] [-- <args...>]")
		return 2
	}
	name := pos[0]
	extra = append(pos[1:], extra...)
	handle, err := newAgentManager().Resume(context.Background(), name, agent.LaunchOptions{
		Background:      *bg,
		Attach:          *attach,
		ResumeSessionID: *sid,
		ExtraArgs:       extra,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv agent resume:", err)
		return 1
	}
	if handle != "" && !*attach {
		fmt.Printf("Resumed %q in background (%s).\n", name, handle)
	}
	return 0
}

func cmdAgentReload(rest []string) int {
	fs := flag.NewFlagSet("agent reload", flag.ContinueOnError)
	waitIdle := fs.Bool("wait-idle", false, "wait until idle before reloading")
	force := fs.Bool("force", false, "interrupt immediately")
	attach := fs.Bool("attach", false, "attach after reload (Herdr)")
	boolFlags := map[string]bool{"wait-idle": true, "force": true, "attach": true}
	if err := fs.Parse(reorderFlagsFirst(rest, boolFlags)); err != nil {
		return 2
	}
	if len(fs.Args()) != 1 {
		fmt.Fprintln(os.Stderr, "usage: liv agent reload <name> [--wait-idle] [--force] [--attach]")
		return 2
	}
	name := fs.Args()[0]
	handle, err := newAgentManager().Reload(context.Background(), name, agent.LaunchOptions{
		WaitIdle: *waitIdle,
		Force:    *force,
		Attach:   *attach,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv agent reload:", err)
		return 1
	}
	if handle != "" && !*attach {
		fmt.Printf("Reloaded %q (%s).\n", name, handle)
	}
	return 0
}

func cmdAgentAttach(rest []string) int {
	if len(rest) != 1 || strings.HasPrefix(rest[0], "-") {
		fmt.Fprintln(os.Stderr, "usage: liv agent attach <name>")
		return 2
	}
	if err := newAgentManager().Attach(context.Background(), rest[0]); err != nil {
		fmt.Fprintln(os.Stderr, "liv agent attach:", err)
		return 1
	}
	return 0
}

func cmdAgentMigrate(rest []string) int {
	before, extra := splitDashDash(rest)
	fs := flag.NewFlagSet("agent migrate", flag.ContinueOnError)
	handoffPath := fs.String("handoff", "", "handoff markdown file path, or '-' to read from stdin")
	newHarness := fs.String("harness", "", "switch harness during migration (claude|codex|agy|opencode)")
	newProfile := fs.String("profile", "", "switch profile during migration")
	bg := fs.Bool("bg", false, "launch new session in Herdr background terminal")
	attach := fs.Bool("attach", false, "attach after background migration")
	noStart := fs.Bool("no-start", false, "archive old session and queue handoff without launching yet")
	waitIdle := fs.Bool("wait-idle", false, "wait until idle before pausing old session")
	force := fs.Bool("force", false, "interrupt immediately if working")
	boolFlags := map[string]bool{"bg": true, "attach": true, "no-start": true, "wait-idle": true, "force": true}
	if err := fs.Parse(reorderFlagsFirst(before, boolFlags)); err != nil {
		return 2
	}
	pos := fs.Args()
	if len(pos) == 0 {
		fmt.Fprintln(os.Stderr, "usage: liv agent migrate <name> [--handoff <path|->] [--harness <h>] [--bg] [--attach] [--no-start]")
		return 2
	}
	name := pos[0]
	extra = append(pos[1:], extra...)

	handoffContent := ""
	if *handoffPath == "-" {
		b, err := io.ReadAll(io.LimitReader(os.Stdin, identity.MaxDocBytes+1))
		if err != nil {
			fmt.Fprintln(os.Stderr, "liv agent migrate: read stdin:", err)
			return 1
		}
		handoffContent = string(b)
	} else if *handoffPath != "" {
		b, err := os.ReadFile(model.ExpandHome(*handoffPath))
		if err != nil {
			fmt.Fprintln(os.Stderr, "liv agent migrate:", err)
			return 1
		}
		handoffContent = string(b)
	}

	handle, err := newAgentManager().Migrate(context.Background(), name, agent.LaunchOptions{
		Background:      *bg,
		Attach:          *attach,
		NoStart:         *noStart,
		WaitIdle:        *waitIdle,
		Force:           *force,
		HandoffContent:  handoffContent,
		HarnessOverride: *newHarness,
		ProfileOverride: *newProfile,
		ExtraArgs:       extra,
	})
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv agent migrate:", err)
		return 1
	}
	if *noStart {
		fmt.Printf("Archived previous session for %q. Run `liv %s` to start the fresh session with queued handoff.\n", name, name)
	} else if handle != "" && !*attach {
		fmt.Printf("Migrated %q to fresh session in background (%s).\n", name, handle)
	}
	return 0
}

func cmdAgentAdopt(rest []string) int {
	fs := flag.NewFlagSet("agent adopt", flag.ContinueOnError)
	asName := fs.String("as", "", "persistent agent name (required)")
	harness := fs.String("harness", "", "harness when adopting a session ID directly without Herdr (claude|codex|agy|opencode)")
	profile := fs.String("profile", "", "launcher profile override")
	cwd := fs.String("cwd", "", "working directory override")
	desc := fs.String("desc", "", "short agent description")
	sessionOverride := fs.String("session", "", "explicit session ID override")
	var roles multiStringFlag
	var metas multiStringFlag
	var extraArgs multiStringFlag
	var docPaths multiStringFlag
	fs.Var(&roles, "role", "role name (repeatable or comma-separated)")
	fs.Var(&roles, "r", "role name shorthand")
	fs.Var(&metas, "meta", "metadata key=value (repeatable)")
	fs.Var(&extraArgs, "arg", "extra harness CLI arg (repeatable)")
	fs.Var(&docPaths, "doc", "explicit markdown doc path (repeatable)")
	waitIdle := fs.Bool("wait-idle", false, "wait until idle before adopting a live Herdr terminal")
	force := fs.Bool("force", false, "interrupt immediately if working")
	resumeNow := fs.Bool("resume", false, "immediately resume in foreground (direct mode) or attach (Herdr mode)")
	attach := fs.Bool("attach", false, "alias for --resume")
	jsonOut := fs.Bool("json", false, "output JSON")

	boolFlags := map[string]bool{"wait-idle": true, "force": true, "resume": true, "attach": true, "json": true}
	if err := fs.Parse(reorderFlagsFirst(rest, boolFlags)); err != nil {
		return 2
	}
	pos := fs.Args()
	if strings.TrimSpace(*asName) == "" || len(pos) != 1 {
		fmt.Fprintln(os.Stderr, "usage: liv agent adopt <herdr-addr | session-id> --as <name> [--harness <h>] [--role <r>...] [--resume|--attach]")
		return 2
	}
	parsedMeta, err := parseMetaPairs(metas)
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv agent adopt:", err)
		return 2
	}

	targetArg := strings.TrimSpace(pos[0])
	opts := agent.AdoptOptions{
		AsName:      strings.TrimSpace(*asName),
		Description: strings.TrimSpace(*desc),
		Harness:     strings.TrimSpace(*harness),
		Profile:     strings.TrimSpace(*profile),
		CWD:         strings.TrimSpace(*cwd),
		Roles:       parseRoleFlags(roles),
		Args:        append([]string(nil), extraArgs...),
		DocPaths:    append([]string(nil), docPaths...),
		Meta:        parsedMeta,
		WaitIdle:    *waitIdle,
		Force:       *force,
		ResumeNow:   *resumeNow || *attach,
	}
	if *harness != "" {
		// Explicit --harness => direct hc-independent adoption by session ID
		opts.SessionID = targetArg
	} else {
		opts.HerdrAddr = targetArg
		opts.SessionID = strings.TrimSpace(*sessionOverride)
	}

	res, err := newAgentManager().Adopt(context.Background(), opts)
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv agent adopt:", err)
		return 1
	}
	if *jsonOut {
		writeCLIJSON(res)
		return 0
	}
	if res.Mode == "direct-session" {
		fmt.Printf("Adopted %s session %s as persistent agent %q (%s)\n", res.Harness, res.SessionID, res.Name, filepath.Base(res.SpecPath))
		if !opts.ResumeNow {
			fmt.Printf("Run `liv %s` to resume under a verified Livery identity.\n", res.Name)
		}
	} else {
		fmt.Printf("Adopted %s into persistent agent %q (harness=%s, session=%s)\n", res.Handle, res.Name, res.Harness, res.SessionID)
	}
	return 0
}

func cmdAgentRestart(rest []string) int {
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

	var addrs []string
	seen := map[string]bool{}
	for _, a := range targets {
		if a == "all-stale" || a == "all" {
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			agents := fleet.CheckRunningAgentsWithOptions(ctx, nil, fleet.CheckAgentsOptions{IncludeResumeInfo: false})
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
