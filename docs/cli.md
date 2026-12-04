# CLI Reference

Livery ships as a single static binary: `liv`.

---

## Direct Harness Launching

```bash
liv <harness> [--role <role>[,<role>...]] [--meta <k=v>] [--doc <path>] [profile] [args...]
liv <harness>
liv run <id-or-harness/profile> [--] [args...]
```

- Supported harnesses: `claude`, `codex`, `opencode`, `openclaw`, `agy` (alias `antigravity`).
- **Verifiable invocation identity**: every `liv`-launched harness receives `LIVERY_IDENTITY_ID` + a 256-bit `LIVERY_IDENTITY_TOKEN` (only `token_sha256` is stored `0600` under `$XDG_STATE_HOME/livery/identities/`).
- **Default profile resolution**: when `<profile>` is omitted (e.g. `liv claude --role builder`), Livery selects the default profile for that harness (`herdr_default_launchers`, `herdr.default_for_harness = true`, `default`, or sole profile; falls back to the raw harness binary if none exist).
- **Verbatim passthrough**: Livery stops parsing pre-flags at `--` or the first unrecognized flag/argument and passes all remaining arguments verbatim via `execve`.
- Calling `liv <harness>` with no arguments lists all configured profiles for that harness along with auth mode, home mode, and secret readiness.

Examples:

```bash
liv claude                                            # List Claude profiles
liv claude --role builder                             # Launch default Claude profile with dynamic builder role docs
liv claude gateway --role builder,reviewer            # Explicit profile + multiple roles
liv claude gateway --dangerously-skip-permissions     # Launch gateway profile
liv claude personal --resume                          # Launch personal Max profile
liv codex --role reviewer --model o3                  # Launch default Codex profile with reviewer role
liv codex zai --full-auto                             # Launch Codex custom provider
liv dry-run claude --role builder                     # Inspect resolved argv, env, home & discovered role docs
liv show claude gateway                               # Show profile metadata & secret status
liv login claude personal                             # Run interactive OAuth login inside profile home
```

---

## Identity & Dynamic Hook Injection

| Command | Description |
|---|---|
| `liv id [whoami] [--json]` | Inspect the current session's verified identity (`id`, `kind`, `agent`, `roles`, `harness`, `session_id`, `meta`, and discovered docs). Fails closed (exit `3`) outside a verified identity. |
| `liv id verify [--json]` | Exit `0` if running inside a verified Livery identity (token hash + PID ancestry + Herdr terminal binding), exit `3` otherwise. |
| `liv id meta get [key] [--json]` | Read one agent-controlled metadata key or the full `meta` map. |
| `liv id meta set <key> <val> [--json-val]` | Set agent-controlled metadata (e.g. `hyphae.handle`, `hyphae.tags`, `status`). Rejects operator-controlled keys (`name`, `roles`, `harness`, etc.) and secret literals, invalidates hook dedup cache, and syncs Herdr terminal labels (`hc label`). |
| `liv id meta unset <key>` | Remove an agent-controlled metadata key and clear its Herdr terminal label. |
| `liv id docs [--json]` | List dynamically resolved role/agent markdown docs (`docs/roles/{role}.md`, `docs/agents/{role}.md`, `roles/{role}.md`, `agents/{role}.md`, `docs/agents/{name}.md`, `agents/{name}.md`, explicit `--doc`, and Livery fallbacks). |
| `liv id handoff <write\|show\|clear>` | Write (`--file` / `--stdin`), display (`--last`), or clear a one-shot handoff note injected on the next session rollover. |
| `liv hook <claude\|codex\|agy\|opencode> <session-start\|user-prompt-submit\|pre-invocation>` | Ultra-fast hook entrypoint (`{}` no-op when unmanaged). Verifies identity, binds `session_id`, and injects dynamic role/agent docs on `SessionStart` (including compaction/resume) and SHA-256-deduped `UserPromptSubmit`/`PreInvocation`. |

---

## Onboarding, Profiles & Session Groups

| Command | Description |
|---|---|
| `liv onboard [--apply] [--json]` | Run guided setup & health checklist (harnesses, `skillshare`, secrets, Herdr mod). `--apply` interactively fixes pending items. |
| `liv status` | Print local `liv` version, secrets backend, loaded profile count, `skillshare` version, and Herdr mod SHA-256 status. |
| `liv list [--json] [--harness <h>]` | List all launcher profiles across harnesses. |
| `liv profile blueprints` | List built-in profile blueprints (Claude Gateway, Claude OAuth, Codex Custom Provider, OpenCode, OpenClaw, Antigravity). |
| `liv profile new [harness name] [flags]` | Interactive blueprint wizard (or flag-driven creation) writing `launchers/<id>.toml`. |
| `liv profile edit <id> [flags]` | Update an existing launcher profile. |
| `liv profile rm <id>` | Delete a launcher profile from `launchers/`. |
| `liv group list [--json]` | Inspect shared memory/session groups and disk usage across Shadow Homes. |
| `liv group set <harness> <profile> <group\|none>` | Assign or clear `session_group` on a profile (e.g. `work`, `personal`). |

---

## Fleet Control Plane

All control-plane commands resolve the repository in priority order:

1. `--repo <dir>`
2. Global prefix `-c <ctx>` / `--context <ctx>` (must precede the subcommand; flags after `liv <harness> <profile>` are never intercepted)
3. `$LIVERY_CONTEXT`
4. `$LIVERY_HOME` / `$LIVERY_REPO`
5. Active `current` context in `$XDG_CONFIG_HOME/livery/contexts.toml` (`~/.config/livery/contexts.toml`)
6. Upward walk from `cwd`, `~/.local/share/livery`, or `~/.config/livery/repo`

| Command | Description |
|---|---|
| `liv -c <ctx> <command> [...]` | Run any command against a named context without changing the persistent default (alias `--context <ctx>`). |
| `liv ctx [list] [--json]` | List configured contexts in `~/.config/livery/contexts.toml` (`*` marks active) with repo path and existence status. |
| `liv ctx use <name>` | Set the persistent `current` context in `contexts.toml`. |
| `liv ctx add <name> <repo-path> [--description "..."] [--use]` | Add or update a named context repo (optionally switching to it immediately with `--use`). |
| `liv ctx rm <name>` | Remove a named context from `contexts.toml`. |
| `liv ctx show [name]` | Print the resolved repository path for the active or named context. |
| `liv source [list] [--json]` | List upstream `[sources.*]` mounted in `inventory.toml`, including cache path, HEAD commit, locked rules, and warnings. |
| `liv source sync [--json]` | Shallow-clone or fast-forward pull remote `[sources.*]` into `$XDG_STATE_HOME/livery/sources/<name>` (and verify local-path sources). |
| `liv promote <source> <category:name> [--branch <br>] [--push] [--json]` | Copy a local item (`skill:`, `mcp:`, `hook:`, `plugin:`, `agent:`, `extra:`, `fragment:`, `profile:`, `launcher:`) into an upstream source checkout and commit cleanly on a feature branch (`livery/promote-<category>-<name>`, never mutating `main`). |
| `liv ui [--host 127.0.0.1] [--port 19400] [--no-open]` | Start the Livery Meta-UI server with live context switching and upstream source badges (auto-reloads seamlessly when `~/.local/bin/liv` is updated). |
| `liv check [--repo <dir>]` | Validate `inventory.toml`, profiles, prompt fragments, MCP/hook specs, and launcher profiles. |
| `liv plan [--target <id>] [--force]` | Compute and display pending `+` / `~` / `-` / `!` changes and `skillshare` diff per environment without writing. Blocks (`!`) if a managed destination was modified on target, changed type, or has un-pulled local/remote Skillshare Git commits since `livery-base` (pass `--force` to preview a forced overwrite). |
| `liv sync [--target <id>] [--allow-dirty] [--force]` | Compile & push Catalog, Matrix, Prompt Fragments, and Launchers to targets, run `skillshare sync`, update `provenance/lock.toml`, advance each host's `livery-base` Git tag, and (when `skillshare_git_remote` is configured) push each host's per-host `env/<target-slug>` branch with upstream tracking (`@{u}`, compatible out-of-the-box with `runkids/skillshare`'s Herdr mod). Refuses to overwrite target-side drift or un-pulled remote commits unless `--force` is passed (always backs up overwritten paths). |
| `liv drift [--target <id>] [--json]` | Inspect edits made directly on environments since their last `livery-base` snapshot. |
| `liv pull [--target <id>] [--dry-run] [--delete]` | Pull host-side Skillshare config and skill edits back into the control plane. |
| `liv audit [--target <id>] [--threshold <sev>] [--json]` | Run stock `skillshare audit` security checks across Catalog or target skills. |
| `liv doctor [--target <id>]` | End-to-end health check: repo validation, config drift, `skillshare` sync state, Herdr mod checksum, and cross-host secret parity. |
| `liv matrix` | Regenerate `provenance/matrix.md` coverage table. |
| `liv migrate [--from <dir>] [--to <dir>]` | Migrate a legacy agent-config repo into the `~/.local/share/livery` XDG layout. |

---

## Environment Discovery & Bootstrap

| Command | Description |
|---|---|
| `liv env discover [--json]` | Discover candidate hosts from the local machine, Herdr (`hc machine ls`), Tailscale (`tailscale status`), and `~/.ssh/config`. |
| `liv env probe <ssh-or-local> [--json]` | Run a zero-prereq POSIX SSH probe reporting OS/arch, NixOS detection, installed harnesses, `liv`/`skillshare` versions, and existing skills. |
| `liv env add <ssh-or-local> [--id <id>] [--profiles ...] [--targets ...]` | Probe and add an environment to `inventory.toml`. |
| `liv env bootstrap <target-id\|--all> [--skillshare]` | Cross-compile `CGO_ENABLED=0` `liv` for the remote OS/arch, stream atomically to `~/.local/bin/liv` over SSH, and optionally install stock `skillshare`. |
| `liv update [skillshare\|harnesses\|all] [--target <id>] [--force] [--no-mod] [--json]` | Update `skillshare` and/or harness CLIs across all reachable servers in parallel (defaults to `all`). |
| `liv harnesses [status\|update\|agents\|restart] [--target <id>] [--force] [--json]` | Check or update harness CLIs across reachable servers, inspect stale running Herdr agents, and restart them with exact session resume. |
| `liv skillshare [status\|update] [--target <id>] [--force] [--no-mod] [--json]` | Check or update `skillshare` CLI binaries across all reachable servers in parallel (SHA-256 verified standalone GitHub releases) plus the local Herdr `skillshare` mod when installed. |
| `liv env remove <target-id>` | Remove an environment from `inventory.toml` without deleting host files. |

---

## Secrets & Companion Apps

| Command | Description |
|---|---|
| `liv secret set [--stdin] <name>` | Store `store:<name>` in macOS Keychain (on Darwin) or `0600` `~/.config/livery/secrets.json` (on Linux) without terminal echo. |
| `liv secret check <name-or-ref>` | Verify whether a secret reference resolves locally. |
| `liv secret list` | List managed `store:` secret names and backend status (never prints values). |
| `liv secret rm <name>` | Delete a managed secret from the local store. |
| `liv secret import-t3 [--dry-run]` | Import API keys configured in local T3 Code settings into `store:` secrets. |
| `liv secrets status [--target <id>]` | Verify cross-host secret existence AND value parity using salted `HMAC-SHA256` digests (raw secrets never cross the wire during status checks). |
| `liv secrets sync [--target <id>]` | Push required `store:` secrets from local Keychain/store to remote hosts over SSH stdin (`0600`). |
| `liv herdr <status\|install-mod\|check-mod\|checksum\|export-mod\|uninstall-mod>` | Manage the embedded `livery-launcher` Herdr mod (`~/.config/herdr-app/mods/livery-launcher` + `Cmd+Shift+N` keybinding). |
| `liv apps status [--json]` | Inspect local Herdr, T3 Code, and OpenClaw installations. |
| `liv apps herdr <list\|sync\|set\|rm>` | Sync or edit Herdr launcher programs & templates. |
| `liv apps t3 <list\|edit\|rm>` | Inspect or update T3 Code custom provider instances while preserving sensitive env keys. |
| `liv apps openclaw <list\|create-profile\|set-plugin\|set-mcp\|rm-mcp>` | Manage OpenClaw profiles, plugins, and MCP servers. |
