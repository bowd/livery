package cli

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"

	"github.com/bowd/livery/internal/identity"
	"github.com/bowd/livery/internal/launcher"
)

type harnessLaunchOpts struct {
	DryRun   bool
	Roles    []string
	Meta     map[string]any
	DocPaths []string
}

func (o harnessLaunchOpts) hasIdentityFlags() bool {
	return len(o.Roles) > 0 || len(o.Meta) > 0 || len(o.DocPaths) > 0
}

// parseHarnessLaunchArgs parses optional Livery pre-flags (`--dry-run`, `--role`/`-r`, `--meta k=v`, `--doc path`)
// and an optional profile name before forwarding all remaining arguments verbatim to the harness.
// Supports both `liv claude --role builder [args...]` and `liv claude gateway --role builder [args...]`.
func parseHarnessLaunchArgs(profiles map[string]map[string]any, harness string, args []string) (profileName string, opts harnessLaunchOpts, passArgs []string, err error) {
	opts.Meta = map[string]any{}
	i := 0
	for i < len(args) {
		a := args[i]
		if a == "--" {
			return profileName, opts, args[i+1:], nil
		}
		switch {
		case a == "--dry-run" || a == "-dry-run":
			opts.DryRun = true
			i++
			continue
		case a == "--role" || a == "-r":
			if i+1 >= len(args) {
				return "", opts, nil, fmt.Errorf("%s requires a role name", a)
			}
			for _, r := range splitCSV(args[i+1]) {
				if err := identity.ValidateRole(r); err != nil {
					return "", opts, nil, err
				}
				opts.Roles = append(opts.Roles, r)
			}
			i += 2
			continue
		case strings.HasPrefix(a, "--role="):
			val := strings.TrimPrefix(a, "--role=")
			parts := splitCSV(val)
			if len(parts) == 0 {
				return "", opts, nil, fmt.Errorf("--role requires a non-empty role name")
			}
			for _, r := range parts {
				if err := identity.ValidateRole(r); err != nil {
					return "", opts, nil, err
				}
				opts.Roles = append(opts.Roles, r)
			}
			i++
			continue
		case a == "--meta":
			if i+1 >= len(args) {
				return "", opts, nil, fmt.Errorf("--meta requires key=value")
			}
			k, v, perr := parseMetaKV(args[i+1])
			if perr != nil {
				return "", opts, nil, perr
			}
			opts.Meta[k] = v
			i += 2
			continue
		case strings.HasPrefix(a, "--meta="):
			k, v, perr := parseMetaKV(strings.TrimPrefix(a, "--meta="))
			if perr != nil {
				return "", opts, nil, perr
			}
			opts.Meta[k] = v
			i++
			continue
		case a == "--doc":
			if i+1 >= len(args) {
				return "", opts, nil, fmt.Errorf("--doc requires a file path")
			}
			opts.DocPaths = append(opts.DocPaths, args[i+1])
			i += 2
			continue
		case strings.HasPrefix(a, "--doc="):
			dp := strings.TrimSpace(strings.TrimPrefix(a, "--doc="))
			if dp == "" {
				return "", opts, nil, fmt.Errorf("--doc requires a non-empty file path")
			}
			opts.DocPaths = append(opts.DocPaths, dp)
			i++
			continue
		}

		// Positional token (not starting with "-")
		if !strings.HasPrefix(a, "-") && profileName == "" {
			if _, rerr := launcher.ResolveHarnessProfile(profiles, harness, a); rerr == nil {
				profileName = a
				i++
				continue
			}
			if !opts.hasIdentityFlags() {
				// Preserve legacy UX: `liv claude nonexistent` reports unknown profile error.
				return a, opts, args[i+1:], nil
			}
			// Identity flags were already provided; treat remaining tokens as harness arguments.
			return "", opts, args[i:], nil
		}

		// Any other flag (e.g. --dangerously-skip-permissions, -c, --model) ends Livery pre-flag parsing.
		return profileName, opts, args[i:], nil
	}
	return profileName, opts, nil, nil
}

func parseMetaKV(raw string) (string, any, error) {
	k, v, ok := strings.Cut(raw, "=")
	if !ok {
		return "", nil, fmt.Errorf("--meta %q must be in key=value format", raw)
	}
	k = strings.TrimSpace(k)
	if err := identity.ValidateMetaKey(k); err != nil {
		return "", nil, err
	}
	if err := identity.ValidateMetaValue(k, v); err != nil {
		return "", nil, err
	}
	return k, v, nil
}

// --- `liv hook <harness> <event>` ---------------------------------------------------------------

func cmdHook(args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Println("usage: liv hook <claude|codex|agy|opencode> <session-start|user-prompt-submit|pre-invocation>")
		return 0
	}
	if len(args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: liv hook <claude|codex|agy|opencode> <session-start|user-prompt-submit|pre-invocation>")
		return 2
	}
	harness := args[0]
	event := args[1]

	// Ultra-fast unmanaged path (<2ms, zero disk/repo I/O).
	id := strings.TrimSpace(os.Getenv(identity.EnvIdentityID))
	if id == "" {
		fmt.Println("{}")
		return 0
	}
	token := strings.TrimSpace(os.Getenv(identity.EnvIdentityToken))

	var stdinBytes []byte
	if st, err := os.Stdin.Stat(); err == nil && (st.Mode()&os.ModeCharDevice) == 0 {
		stdinBytes, _ = io.ReadAll(io.LimitReader(os.Stdin, identity.MaxHookStdinBytes))
	}

	out, warn := identity.HandleHook(
		identity.NewStore(""),
		id, token, harness, event,
		stdinBytes,
		optionalRepoRoot(),
		identity.VerifyOptions{},
	)
	if warn != "" {
		fmt.Fprintf(os.Stderr, "[livery hook] %s\n", warn)
	}
	fmt.Println(string(out))
	return 0
}

// --- `liv id [whoami|verify|meta|docs|handoff]` -------------------------------------------------

func cmdID(args []string) int {
	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help" || args[0] == "help") {
		printIDUsage()
		return 0
	}

	sub := "whoami"
	rest := args
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub = args[0]
		rest = args[1:]
	}

	store := identity.NewStore("")
	opts := identity.VerifyOptions{}

	switch sub {
	case "whoami":
		return cmdIDWhoAmI(store, rest, opts)
	case "verify":
		return cmdIDVerify(store, rest, opts)
	case "meta":
		return cmdIDMeta(store, rest, opts)
	case "docs":
		return cmdIDDocs(store, rest, opts)
	case "handoff":
		return cmdIDHandoff(store, rest, opts)
	default:
		fmt.Fprintf(os.Stderr, "liv id: unknown subcommand %q\n", sub)
		printIDUsage()
		return 2
	}
}

func printIDUsage() {
	fmt.Print(`usage: liv id [command] [options]

Commands:
  whoami [--json]                             show verified identity, roles, meta, and loaded docs
  verify [--json]                             exit 0 if running inside a verified Livery identity
  meta get [key] [--json]                     read one metadata key or the full metadata map
  meta set <key> <value> [--json-val]         update agent-controlled metadata (syncs Herdr labels)
  meta unset <key>                            remove an agent-controlled metadata key
  docs [--json]                               list dynamically discovered role & agent markdown docs
  handoff write [--file <path> | --stdin]     write a handoff note for the next session rollover
  handoff show [--last]                       show pending (or last archived) handoff note
  handoff clear                               clear pending handoff note
`)
}

func cmdIDWhoAmI(store *identity.Store, args []string, opts identity.VerifyOptions) int {
	fs := flag.NewFlagSet("id whoami", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	rec, _, _, err := store.VerifyEnv(opts)
	if err != nil {
		if *asJSON {
			writeCLIJSON(map[string]any{"verified": false, "error": err.Error()})
		} else {
			fmt.Fprintln(os.Stderr, "liv id:", err)
		}
		return identity.ExitUnverified
	}
	docs := identity.DiscoverDocs(rec, "", optionalRepoRoot())
	if *asJSON {
		writeCLIJSON(map[string]any{
			"verified":       true,
			"id":             rec.ID,
			"kind":           rec.Kind,
			"agent":          rec.Agent,
			"os_user":        rec.OSUser,
			"uid":            rec.UID,
			"roles":          rec.Roles,
			"harness":        rec.Harness,
			"profile":        rec.Profile,
			"cwd":            rec.CWD,
			"session_id":     rec.SessionID,
			"herdr_terminal": rec.HerdrTerminal,
			"meta":           rec.Meta,
			"docs":           docs,
			"created_at":     rec.CreatedAt,
		})
		return 0
	}

	fmt.Printf("id             : %s (%s)\n", rec.ID, rec.Kind)
	if rec.Agent != "" {
		fmt.Printf("agent          : %s\n", rec.Agent)
	}
	if rec.OSUser != "" {
		fmt.Printf("os_user        : %s (uid %d)\n", rec.OSUser, rec.UID)
	}
	if len(rec.Roles) > 0 {
		fmt.Printf("roles          : %s\n", strings.Join(rec.Roles, ", "))
	} else {
		fmt.Printf("roles          : (none)\n")
	}
	harnessStr := rec.Harness
	if rec.Profile != "" {
		harnessStr += " / " + rec.Profile
	}
	if harnessStr != "" {
		fmt.Printf("harness        : %s\n", harnessStr)
	}
	if rec.CWD != "" {
		fmt.Printf("cwd            : %s\n", rec.CWD)
	}
	if rec.SessionID != "" {
		fmt.Printf("session_id     : %s\n", rec.SessionID)
	}
	if rec.HerdrTerminal != "" {
		fmt.Printf("herdr_terminal : %s\n", rec.HerdrTerminal)
	}
	if len(rec.Meta) > 0 {
		keys := make([]string, 0, len(rec.Meta))
		for k := range rec.Meta {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		fmt.Println("meta           :")
		for _, k := range keys {
			b, _ := json.Marshal(rec.Meta[k])
			fmt.Printf("  %-20s = %s\n", k, string(b))
		}
	}
	if len(docs) > 0 {
		fmt.Println("docs           :")
		for _, d := range docs {
			fmt.Printf("  [%-15s] %s (%d B)\n", d.Layer, d.Path, d.Bytes)
		}
	}
	return 0
}

func cmdIDVerify(store *identity.Store, args []string, opts identity.VerifyOptions) int {
	fs := flag.NewFlagSet("id verify", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	rec, _, _, err := store.VerifyEnv(opts)
	if err != nil {
		if *asJSON {
			writeCLIJSON(map[string]any{"verified": false, "error": err.Error()})
		} else {
			fmt.Fprintln(os.Stderr, "liv id verify:", err)
		}
		return identity.ExitUnverified
	}
	if *asJSON {
		writeCLIJSON(map[string]any{
			"verified": true,
			"id":       rec.ID,
			"kind":     rec.Kind,
			"agent":    rec.Agent,
			"roles":    rec.Roles,
		})
	} else {
		fmt.Printf("verified: %s (%s)\n", rec.ID, rec.Kind)
	}
	return 0
}

func cmdIDMeta(store *identity.Store, args []string, opts identity.VerifyOptions) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		fmt.Println("usage: liv id meta <get [key] | set <key> <val> [--json-val] | unset <key>>")
		return 0
	}
	act := args[0]
	rest := args[1:]

	switch act {
	case "get":
		fs := flag.NewFlagSet("id meta get", flag.ContinueOnError)
		asJSON := fs.Bool("json", false, "output JSON")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		rec, _, _, err := store.VerifyEnv(opts)
		if err != nil {
			fmt.Fprintln(os.Stderr, "liv id meta get:", err)
			return identity.ExitUnverified
		}
		if fs.NArg() == 0 {
			writeCLIJSON(rec.Meta)
			return 0
		}
		key := fs.Arg(0)
		val, ok := rec.Meta[key]
		if !ok {
			fmt.Fprintf(os.Stderr, "liv id meta get: key %q not set\n", key)
			return 1
		}
		if *asJSON {
			writeCLIJSON(val)
			return 0
		}
		if s, ok := val.(string); ok {
			fmt.Println(s)
		} else {
			writeCLIJSON(val)
		}
		return 0

	case "set":
		fs := flag.NewFlagSet("id meta set", flag.ContinueOnError)
		jsonVal := fs.Bool("json-val", false, "parse value as JSON")
		asJSON := fs.Bool("json", false, "output JSON")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		if fs.NArg() < 2 {
			fmt.Fprintln(os.Stderr, "usage: liv id meta set [--json-val] <key> <value>")
			return 2
		}
		key := fs.Arg(0)
		rawVal := strings.Join(fs.Args()[1:], " ")
		var val any = rawVal
		if *jsonVal {
			if err := json.Unmarshal([]byte(rawVal), &val); err != nil {
				fmt.Fprintf(os.Stderr, "liv id meta set: invalid JSON value: %v\n", err)
				return 2
			}
		}
		_, id, token, err := store.VerifyEnv(opts)
		if err != nil {
			fmt.Fprintln(os.Stderr, "liv id meta set:", err)
			return identity.ExitUnverified
		}
		rec, err := store.MetaSet(id, token, key, val, opts)
		if err != nil {
			fmt.Fprintln(os.Stderr, "liv id meta set:", err)
			return 1
		}
		if *asJSON {
			writeCLIJSON(map[string]any{"ok": true, "key": key, "value": rec.Meta[key]})
		} else {
			b, _ := json.Marshal(rec.Meta[key])
			fmt.Printf("%s = %s\n", key, string(b))
		}
		return 0

	case "unset", "rm", "delete":
		if len(rest) < 1 {
			fmt.Fprintln(os.Stderr, "usage: liv id meta unset <key>")
			return 2
		}
		key := rest[0]
		_, id, token, err := store.VerifyEnv(opts)
		if err != nil {
			fmt.Fprintln(os.Stderr, "liv id meta unset:", err)
			return identity.ExitUnverified
		}
		if _, err := store.MetaUnset(id, token, key, opts); err != nil {
			fmt.Fprintln(os.Stderr, "liv id meta unset:", err)
			return 1
		}
		fmt.Printf("unset %s\n", key)
		return 0

	default:
		fmt.Fprintf(os.Stderr, "liv id meta: unknown action %q (use get|set|unset)\n", act)
		return 2
	}
}

func cmdIDDocs(store *identity.Store, args []string, opts identity.VerifyOptions) int {
	fs := flag.NewFlagSet("id docs", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "output JSON")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	rec, _, _, err := store.VerifyEnv(opts)
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv id docs:", err)
		return identity.ExitUnverified
	}
	docs := identity.DiscoverDocs(rec, "", optionalRepoRoot())
	if docs == nil {
		docs = []identity.DocRef{}
	}
	if *asJSON {
		writeCLIJSON(docs)
		return 0
	}
	if len(docs) == 0 {
		fmt.Println("No role or agent docs discovered for this identity.")
		return 0
	}
	for _, d := range docs {
		fmt.Printf("  [%-15s] %-56s %6d B  %s\n", d.Layer, d.Path, d.Bytes, d.SHA256[:12])
	}
	return 0
}

func cmdIDHandoff(store *identity.Store, args []string, opts identity.VerifyOptions) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		fmt.Println("usage: liv id handoff <write [--file <path> | --stdin] | show [--last] | clear>")
		return 0
	}
	act := args[0]
	rest := args[1:]

	_, id, token, err := store.VerifyEnv(opts)
	if err != nil {
		fmt.Fprintln(os.Stderr, "liv id handoff:", err)
		return identity.ExitUnverified
	}

	switch act {
	case "write":
		fs := flag.NewFlagSet("id handoff write", flag.ContinueOnError)
		filePath := fs.String("file", "", "read handoff markdown from file")
		fromStdin := fs.Bool("stdin", false, "read handoff markdown from stdin")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		var content string
		switch {
		case *filePath != "":
			b, rerr := os.ReadFile(*filePath)
			if rerr != nil {
				fmt.Fprintln(os.Stderr, "liv id handoff write:", rerr)
				return 1
			}
			content = string(b)
		case *fromStdin || fs.NArg() == 0:
			b, rerr := io.ReadAll(io.LimitReader(os.Stdin, identity.MaxDocBytes+1))
			if rerr != nil {
				fmt.Fprintln(os.Stderr, "liv id handoff write:", rerr)
				return 1
			}
			content = string(b)
		default:
			content = strings.Join(fs.Args(), " ")
		}
		if strings.TrimSpace(content) == "" {
			fmt.Fprintln(os.Stderr, "liv id handoff write: empty handoff content")
			return 2
		}
		p, werr := store.WriteHandoff(id, token, content, opts)
		if werr != nil {
			fmt.Fprintln(os.Stderr, "liv id handoff write:", werr)
			return 1
		}
		fmt.Printf("handoff saved: %s\n", p)
		return 0

	case "show":
		fs := flag.NewFlagSet("id handoff show", flag.ContinueOnError)
		last := fs.Bool("last", false, "show last archived handoff instead of pending")
		if err := fs.Parse(rest); err != nil {
			return 2
		}
		p, content, rerr := store.ReadHandoff(id, token, *last, opts)
		if rerr != nil {
			fmt.Fprintln(os.Stderr, "liv id handoff show:", rerr)
			return 1
		}
		if p == "" {
			fmt.Println("No handoff recorded.")
			return 0
		}
		fmt.Print(content)
		if !strings.HasSuffix(content, "\n") {
			fmt.Println()
		}
		return 0

	case "clear":
		if cerr := store.ClearHandoff(id, token, opts); cerr != nil {
			fmt.Fprintln(os.Stderr, "liv id handoff clear:", cerr)
			return 1
		}
		fmt.Println("pending handoff cleared")
		return 0

	default:
		fmt.Fprintf(os.Stderr, "liv id handoff: unknown action %q (use write|show|clear)\n", act)
		return 2
	}
}

func writeCLIJSON(v any) {
	enc := json.NewEncoder(os.Stdout)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}
