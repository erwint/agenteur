# AGENTS.md

Guidance for coding agents (Claude Code, Codex, and others) working in this repository.

## What this is

`agenteur` (formerly coai) is a single-binary Go MCP server (stdio transport) that lets Claude Code, Codex CLI, and other MCP clients coordinate through durable tasks, messages, and advisory file leases. Every client spawns its **own** `agenteur` process; the processes share state only through one SQLite database (WAL mode, `modernc.org/sqlite`, pure Go, no cgo).

## Commands

```bash
make test                     # go test ./...
make lint                     # go vet ./...
make build                    # stripped ./agenteur binary
./scripts/build-plugin.sh     # build bin/agenteur, which the plugin launchers use instead of downloading a release
go test -run TestFileLease .  # single test (everything is in package main at the repo root)
./scripts/run.sh --check-codex  # verify the Codex app-server connection and exit
```

CI (`.github/workflows/ci.yml`) runs test, vet, and build. Releases are made by pushing a `vX.Y.Z` tag; GoReleaser publishes the archives.

## Architecture

- `main.go` dispatches the `watch` subcommand and registers every MCP tool as a thin wrapper over `Broker`. Tool results are JSON text built by `text(...)`, and errors are usually returned **in the payload** (`"error": ...`, `"codex_error": ...`) rather than as MCP errors. Keep that convention.
- `broker.go` holds the SQLite schema (created inline in `NewBroker`) and all persistence. IDs come from `time.Now().UnixNano()`. The default DB path is `<UserConfigDir>/agenteur/state.db` (coai's `<UserConfigDir>/coai/state.json` where it exists, see below), or `AGENTEUR_STATE` / `COAI_STATE` / `-state`. The `.json` name is kept for compatibility even though the file is SQLite.
- Cross-process waiting works by polling. `Broker.Await` polls the tasks table every 200ms until the task is completed, failed or cancelled; a claimed (`running`) task keeps it waiting.
- Push delivery (`events.go`): events (a message to the agent, a task assigned to it, the final state of a task it created, another agent joining, changing its role or leaving) are derived from the messages and tasks tables. Join/role/leave notices are rows in `messages` with `kind` `joined`/`role`/`left`, one per other agent, stored with `acked=1` so they never appear in `inbox` or `list_session`. `Join` emits one only for a new agent or a changed role, not for reconnects. Delivery state lives in the `notified` columns. Every sender calls `ClaimEvent` (compare-and-set) before delivering and `UnclaimEvent` if delivery fails, so each event goes out once across processes. Columns added after the first schema go through `migrate()`, which marks existing rows as delivered.
- Claude delivery (`watch.go`): Claude Code 2.1.224+ gives each session an inbox socket and exports `CLAUDE_CODE_MESSAGING_SOCKET`/`CLAUDE_CODE_MESSAGING_TOKEN` to its MCP servers, hooks and commands. When they are set, the MCP server runs `inboxOnce` each second: it claims its session's pending events and posts them as one message (`postInbox`: an auth line `{"type":"auth","token":…}`, then `{"type":"user","message":{"role":"user","content":…}}`, newline-delimited, found in the CLI's own help text since the docs leave it out). The inbox starts a turn in an idle session and is read between tool calls in a busy one; it rejects bursts, hence one message. It gives no acknowledgement, and a session whose `crossSessionInbound` is `hold` or `refuse` parks or drops the message, so `inboxDelivers` (`inbound.go`) resolves that setting as Claude Code does (managed policy and its drop-ins, then user settings; project and local settings can only make it stricter; an unknown value counts as `hold`) and the inbox is used only when it comes out `accept`. Otherwise the monitor delivers. Where the inbox delivers, the monitor still runs but takes only events pending for `inboxGrace` (10s), as when the inbox loop is failing or its MCP server has gone. It records the same `watchers` heartbeat as the monitor. A resumed conversation's new MCP server keeps the session ID and delivers at once, so `session-start` stays silent when `inboxDelivers`. Older versions use the monitor: the plugin monitor runs `agenteur watch`, which prints one line per event. Each line becomes a notification that wakes the session, so it must print nothing else. It finds its agents through `CLAUDE_CODE_SESSION_ID`/`CLAUDE_PID`, which `join_session` stores on the agent row. A later join from the same Claude session takes them over. A resumed conversation keeps its `CLAUDE_CODE_SESSION_ID` but not its monitors, so the plugin's `SessionStart` hook (matcher `resume`) runs `agenteur session-start`. When an agent row still carries that session ID, it writes an instruction to invoke the join skill to stderr and exits 2; otherwise it prints nothing and exits 0. The hook is marked `asyncRewake`, so that exit wakes the model with the stderr text. Codex has the same hook in `.codex-plugin/hooks.json` (the manifest's `hooks`; not `hooks/hooks.json`, which Claude Code would load too). There the hook's `session_id` is the thread ID, so `session-start` finds the agent that joined from that thread last (`ThreadAgent`) and prints the request as `hookSpecificOutput.additionalContext` on stdout, exiting 0: a Codex `SessionStart` hook cannot start a turn, and Codex runs it with the first turn after the resume, so the agent rejoins then. Codex only runs plugin hooks the user has trusted. An `initialUserMessage` is no substitute: interactive Claude Code reads it from a resume hook but never submits it. An `always` monitor is no substitute: one that keeps running shows up as background work on exit in every session, and one that exits wakes the session with a task notification. The monitor starts only when the `join` skill (`skills/join`) is invoked: its trigger must be `on-skill-invoke:agenteur:join`, because Claude Code compares it with the plugin-qualified skill name, exactly as given, so the MCP instructions steer Claude to the skill. Each watch loop records a heartbeat in the `watchers` table; a Claude `join_session` waits up to 5s for one and otherwise returns a `warning` telling the agent to invoke the skill.
- Codex delivery (`codex.go`): the Codex agent's own MCP process polls each second and sends events with `thread/queue/add` (falling back to `thread/inject_items` for ephemeral threads and for a Codex that knows no `thread/queue/add`, which it reports as an unknown variant). The app-server does not deduplicate `clientUserMessageId`, so the claim is what prevents duplicates. Each app-server call opens a fresh WebSocket on the Unix socket (`AGENTEUR_CODEX_SOCKET` or `COAI_CODEX_SOCKET`, else `$CODEX_HOME/app-server-control/app-server-control.sock`) with a 10s deadline and the `initialize`/`initialized` handshake. Threads are verified with `thread/read` before being registered.Codex keeps queued submissions with the thread, not with the app-server: `thread/queue/add` on an app-server that has not loaded the thread is picked up by the process that hosts it, such as a TUI that runs its threads in an in-process app-server listening on no socket (as when a wrapper starts it). Tested with Codex 0.171; 1.5.0 assumed otherwise and stopped delivering to such threads. A process whose agent has no thread (it has not joined, as after `codex resume`) and that does not run under Claude delivers instead for every registered agent with pending events whose thread is in `thread/loaded/list`; the app-server unloads threads no client subscribes to, so those are the open ones. A thread hosted in-process is never listed there, so until it has joined again after a resume, the Codex plugin also delivers through hooks that run inside Codex (`codexHook`, `agenteur codex-hook stop|prompt`): `Stop` claims the thread's pending events and exits 2 with them on stderr, which continues the turn, and `UserPromptSubmit` adds them to the user's prompt as `additionalContext`. Events are claimed, so the hooks and the queue never deliver one twice. A joined process queues its own agent's events without checking `thread/loaded/list`. Codex 0.173 turned on MCP connection sharing: an app-server then runs one MCP process for all its threads when the server speaks MCP 2026-07-28, which the Go SDK does (it answers `server/discover`). So a process tracks every agent that joined through it, delivers for each (`deliverJoined`), and keeps delivering for open threads after the first join, since another thread it serves may not have joined again yet. Setting `CODEX_MCP_PROTOCOL_VERSION=2025-06-18` in the server's `env` opts out of sharing, but Codex then refuses to start the server once `mcp_2026_07_28` is on (tested with 0.172), so don't.
- Status (`status.go`): every MCP process outside Claude records a heartbeat each second in the `pollers` table (pid, the agent it joined as, version, last delivery error). `agenteur status` and the `status` MCP tool (skill `skills/status`) read it next to the watchers, the agents, their pending events and `thread/loaded/list`, so a missing delivery path shows up without reading logs. Status only reads; keep it that way.
- Tests stand up fake app-servers on temporary Unix sockets (see `codex_test.go`, `broker_test.go`).

## Plugin packaging

- Claude: `.claude-plugin/plugin.json` points to `.claude-mcp.json`, which runs `scripts/run.sh`, and declares the `events` monitor (`run.sh watch`). `run.sh` runs `bin/agenteur` if a local build exists. Otherwise it runs `~/.local/bin/agenteur`, which is shared by both plugins, installing the latest release there on first use. It deliberately ignores any other `agenteur` on `PATH`. Before starting agenteur it updates the binary if it is older than `scripts/requires-agenteur`.
- Claude manifest under Codex: Codex 0.165 also loads a plugin that has only `.claude-plugin/plugin.json`, which is what plugin sync tools copy into Codex. It then starts `.claude-mcp.json` in `CODEX_HOME`, without `CLAUDE_PLUGIN_ROOT` or `PLUGIN_ROOT` and without substituting `${CLAUDE_PLUGIN_ROOT}`, so that config carries `"cwd": "."` (resolved against the plugin directory) and looks for `run.sh` there as well. It loads no hooks from the manifest. Keep the Claude hook and launchers working without `CLAUDE_PLUGIN_ROOT` all the same, and test changes to them in both clients.
- Marketplaces: the repository root is the plugin for both clients. `.claude-plugin/marketplace.json` (Claude) and `.agents/plugins/marketplace.json` (Codex, `"path": "./"`) both name the marketplace `agenteur`, so users install `agenteur@agenteur` from `erwint/agenteur` in either client. Keep the names in step.
- Codex: `.codex-plugin/plugin.json` runs `scripts/run-codex.sh` through `sh -c` with `"cwd": "."`. Codex 0.162 neither expands `${CLAUDE_PLUGIN_ROOT}` nor sets a plugin-root variable for MCP servers, and resolves only `cwd` (not `command`) against the plugin directory, so the MCP process runs in the plugin cache and agents must pass their own `cwd` to `join_session`. Codex also passes MCP servers only a minimal environment plus the variables named in `env_vars`, so any variable agenteur or its launchers read must be listed there. The calling thread arrives in each tool call's `_meta.threadId` (`callerThread`), not in `CODEX_THREAD_ID`. With the daemon, Codex starts MCP servers inside the app-server daemon (started again when a thread is resumed), so their environment is the daemon's, not the TUI's, and they run inside whatever sandbox the daemon runs in. That script runs `--check-codex` and only if it fails runs `codex app-server daemon start` (unless `AGENTEUR_CODEX_SOCKET` or `COAI_CODEX_SOCKET` is set) and checks again, then execs `run.sh`. Never start the daemon unconditionally: `codex` on PATH may be a wrapper that refuses to run inside the daemon's sandbox or replaces a daemon it did not start, and under `set -e` either kills agenteur for every thread. It must never install or replace the Codex binary. Diagnostics must go to stderr, because stdout is the MCP stream.
- **Versions:** the binary's version comes from the git tag (`-X main.version`, set by GoReleaser and by `git describe` in `make build` / `build-plugin.sh`). Archives have no version in their names, so `run.sh` installs from `releases/latest/download/`, and `update.go` checks `releases/latest` once a day and replaces the binary. Builds whose version is `dev` or a `git describe` string are never replaced. The plugin version is separate: see [Versions](#versions) below.

## Coming from coai

agenteur was called coai. coai's final release in `erwint/coai` (v0.5.0, the bridge) packages agenteur as `coai_<os>_<arch>` archives, so every installed coai updated itself into agenteur at `~/.local/bin/coai`, where the old coai plugins still start it. Keep these promises to those installs:

- **Running as coai:** the binary must keep working when started as `coai` by an old plugin (`startedAsCoai`). Then `join_session` adds a `notice` (`switchNotice`, per client kind) asking the agent to offer the switch and, once the user agrees, run the client's plugin commands, installing agenteur before removing coai. The MCP instructions ask it to pass the notice on.
- **Updates:** an install named `coai` updates in place from `erwint/agenteur` and gains an `agenteur` symlink beside it (`applyRelease`). Releases must keep publishing `agenteur_<os>_<arch>.tar.gz` holding a binary named `agenteur`.
- **Database:** coai and agenteur processes may share one database, so `defaultState` keeps using `<UserConfigDir>/coai/state.json` when it exists and never moves it; new machines get `<UserConfigDir>/agenteur/state.db`. Schema changes only go through `migrate()`, so older processes keep working.
- **Settings:** `setting()` reads `AGENTEUR_<NAME>`, then coai's `COAI_<NAME>`; keep accepting both, and list every name the Codex launcher needs in `env_vars`.
- **erwint/coai:** never publish another release there. Its latest release must stay the bridge, which is what old updaters install.

## Versions

agenteur has two versions, and they change independently.

- **Plugin version:** the `version` field in `.claude-plugin/plugin.json` and `.codex-plugin/plugin.json`. Claude Code and Codex install a plugin update only when this string changes.
- **Binary version:** taken from the git tag at build time (`-X main.version`). It is never written in the source. Installed binaries update themselves from `releases/latest` once a day.
- **Required binary:** `scripts/requires-agenteur` names the oldest agenteur release the plugin works with. Before starting agenteur, `run.sh` runs `agenteur update` when the installed binary is older, instead of waiting for the daily check.

`scripts/check-versions.sh` enforces the rules below and runs in CI on every push and pull request. Run it before pushing.

### When to bump the plugin version

Bump it when a change touches a file the plugins run or read at runtime. The authoritative list is `PLUGIN_FILES` in `scripts/check-versions.sh`:

- `.claude-plugin/plugin.json` and `.codex-plugin/plugin.json` (other than the version itself)
- `.claude-mcp.json`
- `scripts/run.sh`, `scripts/run-codex.sh` and `scripts/requires-agenteur`
- `skills/`

Don't bump it for Go code, tests, the README, `AGENTS.md`, CI, or the development scripts (`build-plugin.sh`, `check-versions.sh`, `release.sh`). Those reach users as a new binary or not at all. If you add a file the plugins use at runtime, add it to `PLUGIN_FILES`.

How to bump:

- Use `scripts/release.sh plugin X.Y.Z`. It sets the version in both manifests, runs the checks, commits, and tags the commit `plugin-vX.Y.Z`. Push the commit and the tag yourself.
- Keep both manifests at the same version.
- Never add `version` to the marketplace entries (`.claude-plugin/marketplace.json`, `.agents/plugins/marketplace.json`): the manifests are the only source, so a second copy can only drift.
- Bump once per push, not once per commit. If `git diff origin/main -- .claude-plugin/plugin.json` already shows a bump, leave it. Bump in the same commit as the plugin change, or in a follow-up commit before pushing.
- Use semver:
  - **Patch:** fixes and wording changes in scripts or skills.
  - **Minor:** a new skill, monitor, hook or MCP server, a new launcher behaviour, or a raised `requires-agenteur`.
  - **Major:** renaming or removing a skill or another component users invoke.

### When to raise `requires-agenteur`

Raise it when a plugin file starts using something the binary gained in a later release: a subcommand, a flag, a tool, or a line format the monitor or skills depend on. Don't raise it just because a newer binary exists; the daily self-update already delivers that.

Raising it changes `scripts/requires-agenteur`, so the plugin version goes up too. In order:

1. Merge the binary change and release it: `scripts/release.sh binary X.Y.Z`. This tags, pushes the tag and waits until GoReleaser has published the archives.
2. Release the plugin with the new requirement: `scripts/release.sh plugin A.B.C --requires X.Y.Z`, then push.

Doing it the other way round would ship a plugin that requires a binary nobody can download. `check-versions.sh` fails if `requires-agenteur` is newer than the newest release tag.

### Releasing the binary

- Use `scripts/release.sh binary X.Y.Z` (or tag `vX.Y.Z` and push the tag). GoReleaser builds and publishes the archives. Don't edit any file to set the binary version.
- Don't tag a binary release for a plugin-only change, and don't bump the plugin for a binary-only change.
- Tags: `vX.Y.Z` is a binary release and triggers GoReleaser. `plugin-vX.Y.Z` only marks a plugin release. Version stamping (`git describe --match 'v[0-9]*'`, and `GORELEASER_CURRENT_TAG` in the release workflow) ignores plugin tags.
