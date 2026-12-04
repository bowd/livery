# CLI Reference

Livery ships as a single static binary: `liv`.

---

## Direct Harness Launching

```bash
liv <harness> [--dry-run] [--role <role>[,<role>...]] [--meta <k=v>] [--doc <path>] [profile] [args...]
liv <harness>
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
liv claude --dry-run --role builder                   # Inspect resolved argv, env, home & discovered role docs
```

---

## Identity & Running Agents

| Command | Description |
|---|---|
| `liv id [whoami] [--json]` | Inspect the current session's verified identity (`id`, `kind`, `agent`, `roles`, `harness`, `session_id`, `meta`, and discovered docs). Fails closed (exit `3`) outside a verified identity. |
| `liv id verify [--json]` | Exit `0` if running inside a verified Livery identity (token hash + PID ancestry + Herdr terminal binding), exit `3` otherwise. |
| `liv id meta get [key] [--json]` | Read one agent-controlled metadata key or the full `meta` map. |
| `liv id meta set <key> <val> [--json-val]` | Set agent-controlled metadata (e.g. `hyphae.handle`, `hyphae.tags`, `status`). Rejects operator-controlled keys (`name`, `roles`, `harness`, etc.) and secret literals, invalidates hook dedup cache, and syncs Herdr terminal labels (`hc label`). |
| `liv id meta unset <key>` | Remove an agent-controlled metadata key and clear its Herdr terminal label. |
| `liv id docs [--json]` | List dynamically resolved role/agent markdown docs (`docs/roles/{role}.md`, `docs/agents/{role}.md`, `roles/{role}.md`, `agents/{role}.md`, `docs/agents/{name}.md`, `agents/{name}.md`, explicit `--doc`, and Livery fallbacks). |
| `liv id handoff <write\|show\|clear>` | Write (`--file` / `--stdin`), display (`--last`), or clear a one-shot handoff note injected on the next session rollover. |
| `liv agent [ls] [--stale] [--json]` | List running Herdr agents across local & remote machines (`--stale` filters to agents running older harness binaries). |
| `liv agent restart [--force] [--detach] [--cancel] <addr...\|all-stale>` | Restart running Herdr agents on updated harness binaries with exact session resume (`--detach` waits for idle in background; `--force` interrupts immediately). |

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
| `liv ui [--host 127.0.0.1] [--port 19400] [--no-open]` | Start the Livery Meta-UI server with live context switching and upstream source badges (auto-reloads seamlessly when `~/.local/bin/liv` is updated). |
| `liv plan [--target <id>] [--force]` | Compute and display pending `+` / `~` / `-` / `!` changes and `skillshare` diff per environment without writing. Blocks (`!`) if a managed destination has un-pulled local/remote changes since `livery-base` (pass `--force` to preview a forced overwrite). |
| `liv sync [--target <id>] [--allow-dirty] [--force]` | Compile & push Catalog, Matrix, Prompt Fragments, and Launchers to targets, run `skillshare sync`, update `provenance/lock.toml`, advance each host's `livery-base` Git tag, and push per-host `env/<target-slug>` branches when `skillshare_git_remote` is configured. |
| `liv pull [--status] [--target <id>] [--dry-run] [--delete] [--json]` | Pull host-side Skillshare config and skill edits back into the control plane, or inspect host edits vs `livery-base` without pulling (`--status`). |
| `liv check [--audit] [--target <id>] [--threshold <sev>] [--json]` | Validate `inventory.toml`, profiles, prompt fragments, MCP/hook specs, and launcher profiles — or run stock `skillshare audit` security checks (`--audit`). |
| `liv doctor [--local\|--fix] [--target <id>] [--json]` | End-to-end fleet health check (`--local` prints fast local status & Herdr mod SHA-256; `--fix` runs the guided setup checklist and interactively applies fixes). |
| `liv ctx [list\|use\|add\|rm\|show]` | Manage named control-plane contexts in `~/.config/livery/contexts.toml`. |
| `liv source [list\|sync\|promote]` | List mounted `[sources.*]`, clone/pull remote sources (`sync`), or promote a local `cat:item` onto a clean feature branch in an upstream source (`promote <src> <cat:item> [--branch <br>] [--push]`). |

---

## Profiles, Secrets, Environments & Updates

| Command | Description |
|---|---|
| `liv profile [list] [--json] [--harness <h>]` | List all launcher profiles across harnesses. |
| `liv profile show <harness> <profile>` | Show profile metadata and secret status as JSON. |
| `liv profile login <harness> <profile>` | Run interactive OAuth login inside a profile's home. |
| `liv profile new [harness name] [flags]` | Interactive blueprint wizard (or flag-driven creation) writing `launchers/<id>.toml`. |
| `liv profile edit <id> [flags]` | Update an existing launcher profile. |
| `liv profile rm <id>` | Delete a launcher profile from `launchers/`. |
| `liv profile group <list\|set>` | Inspect shared memory/session groups or assign/clear `session_group` on a profile (`set <harness> <profile> <group\|none>`). |
| `liv profile blueprints` | List built-in profile blueprints. |
| `liv secret set [--stdin] <name>` | Store `store:<name>` in macOS Keychain or `0600` `~/.config/livery/secrets.json` without terminal echo. |
| `liv secret rm <name>` | Delete a managed secret from the local store. |
| `liv secret list` | List managed `store:` secret names and backend status (never prints values). |
| `liv secret check <name-or-ref>` | Verify whether a secret reference resolves locally. |
| `liv secret status [--target <id>]` | Verify cross-host secret existence AND exact byte parity using salted `HMAC-SHA256` digests. |
| `liv secret sync [--target <id>]` | Push required `store:` secrets from local Keychain/store to remote hosts over SSH stdin (`0600`). |
| `liv secret import-t3 [--dry-run]` | Import API keys configured in local T3 Code settings into `store:` secrets. |
| `liv env [ls] [--json]` | List configured environments in `inventory.toml` with SSH target, profiles, effective harnesses, and Git branch. |
| `liv env show <id> [--json]` | Show full configuration, integrations, default launchers, Git sync settings, and assigned counts for an environment. |
| `liv env edit <id> [flags]` | Edit an environment (`--ssh`, `--profiles`/`--add-profile`/`--rm-profile`, `--targets`, `--mode`, `--git-remote`, `--default-launcher`, `--install-harnesses`, etc.). |
| `liv env discover [--json]` | Discover candidate hosts from local, Herdr (`hc machine ls`), Tailscale, and `~/.ssh/config`. |
| `liv env probe <ssh-or-local> [--json]` | Zero-prereq POSIX SSH probe reporting OS/arch, NixOS, harnesses, `liv`/`skillshare` versions, and existing skills. |
| `liv env add <ssh-or-local> [--id <id>] [--profiles ...] [--targets ...]` | Probe and add an environment to `inventory.toml`. |
| `liv env rm <target-id>` | Remove an environment from `inventory.toml` without deleting host files. |
| `liv env bootstrap <target-id\|--all> [--skillshare] [--harnesses]` | Cross-compile `CGO_ENABLED=0` `liv` for the remote OS/arch and stream atomically to `~/.local/bin/liv` over SSH. |
| `liv update [all\|harnesses\|skillshare] [--check] [--local] [--target <id>] [--force] [--no-mod] [--json] [harness...]` | Check (`--check`) or update/install harness CLIs and/or `skillshare` across reachable servers (or locally with `harnesses --local`). |
| `liv apps status [--json]` | Inspect local Herdr, T3 Code, and OpenClaw installations. |
| `liv apps herdr <list\|sync\|status\|install-mod\|check-mod\|checksum\|export-mod\|uninstall-mod>` | Sync Herdr programs/templates and manage the embedded `livery-launcher` & `livery-harnesses` mods. |
| `liv apps t3 [list]` | List T3 Code custom provider instances (edit via `liv ui`). |
| `liv apps openclaw [list]` | List OpenClaw profiles (edit via `liv ui`). |
| `liv version` | Print `liv` version, commit, and build timestamp. |
