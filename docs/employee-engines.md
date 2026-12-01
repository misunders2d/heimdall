# Employee turns on every engine (MEL-846)

An employee turn can run on any engine that has an employee launch boundary:
OMP, Codex, Claude and Pi (AGY stays refused). Each one gets the same
capability set employee Pi has:

- the caller's **own** Mellanni MCP, and Linear only with `mcp.linear`;
- shared instructions and skills under `/opt/assistant`, readable;
- no owner tools: T3, owner Slack, Memento, workspace-cli, claude.ai or
  ChatGPT connectors, shell, edit or write;
- Memento fully off (`MEMENTO_PROCESSING=1`, no memory MCP or hooks);
- no owner credentials, refresh tokens or transcripts;
- the `heimdall-employee` OS account, a 25-minute process limit, no warm reuse.

`employee_harnesses` may list any of `omp`, `codex`, `claude`, `pi`. Nothing
is enabled by default. Listing an engine is the owner's decision, made after
that engine's hub probe passes (below). **Codex stays off** until its probe
passes: its bubblewrap sandbox failed on the hub before
([employee-native-validation.md](employee-native-validation.md)), so its
read/network enforcement is unverified.
Employees never choose an engine: the default order skips an engine that is
not listed (Codex) and the next listed one answers, with no note about the
skip.

## Business MCP: one sign-in, root-side broker

Optional `employee_mcp` turns on Heimdall's own sign-in broker
(`internal/mcpoauth`, the same shape as `employee_google`):

```json
"employee_mcp": { "enabled": true }
```

`redirect_uri` defaults to `http://127.0.0.1:33418/callback`, a loopback
address nothing listens on. The employee, in a private DM, sends
`mcp login mellanni` (or `linear` with `mcp.linear`), opens the link, signs in
with their own account, and pastes the final address the browser could not
load back into the same DM within 10 minutes. `mcp status` lists their
connected servers; `mcp logout <server>` removes one.

- Discovery follows the MCP authorization spec (protected-resource metadata,
  then authorization-server metadata), dynamic client registration, PKCE
  S256 and the `resource` parameter. Every endpoint must be HTTPS. The
  protected-resource metadata must name exactly the configured server URL,
  and the authorization server's `issuer` must equal the one it names.
- A token without `expires_in` counts as short-lived and is renewed before
  every turn. A renewal that cannot be stored (its rotated refresh token
  would be lost) fails that server for the turn, is logged, and the caller
  is asked to sign in again.
- Refresh tokens and client registrations stay root-only:
  `<data_dir>/mcp-employees/<caller-digest>/` (0700 directories, 0600
  files, no symlinks). The digest rules are `employee_google`'s.
- Each turn gets only the current access token, renewed as root when it
  could expire mid-turn, written into the engine's native MCP config:
  - Claude: `--strict-mcp-config --mcp-config <lease>/mcp.json` (an `http`
    server with an `Authorization` header). A file, never argv.
  - Codex: one `mcp_servers` table; approved servers fully defined with
    `bearer_token_env_var`, every other one disabled.
  - OMP: `mcp.json` in the disposable agent directory, and the only MCP
    source: the lease's `config.yml` sets `mcp.enableProjectConfig: false`
    and disables the Claude, Codex, Cursor, Gemini, OpenCode, VS Code,
    Windsurf, plugin and project `mcp.json` discovery providers. On OMP
    19.2.1 a test with marker servers showed only the agent-directory
    `mcp.json` loading; without the settings, project `.mcp.json` and
    `.omp/mcp.json` also loaded. The probe fails on any `mcp__` tool that is
    not the caller's own server.
    `disabledProviders` switches those providers off for every capability,
    so their context files, skills and rules are not discovered either;
    employee OMP reads `AGENTS.md` and `skills` from the lease (linked to
    `/opt/assistant`). The same key also lists disabled model providers;
    none of the names above is one, and a seeded lease still lists
    `openai-codex` models (checked on 19.2.1).
- Guards admit only tools of the approved servers. Claude/Codex names
  (`mcp__<server>__<tool>`) are matched on the exact server. OMP names
  (`mcp__<server>_<tool>`) cannot tell `mellanni_x` from `mellanni`, and its
  tool event has no server field, so pinning OMP discovery to the lease is
  what excludes a look-alike server.
- Callbacks never enter a queue, session, log or model prompt. Slack
  callbacks bypass raw-event staging, as before.
- Which store a sign-in reaches:

  | Enabled employee engines | `mcp login <server>` | Pi turns read | Other engines read |
  |---|---|---|---|
  | only `pi` | Pi's native sign-in | Pi's native store | — |
  | `pi` and any of `omp`/`codex`/`claude` (broker on) | Heimdall broker | Pi's native store | broker store |
  | only non-Pi engines (broker on) | Heimdall broker | — | broker store |

  The two stores are separate. With both kinds enabled, an employee who
  uses Pi also sends `!pi mcp login mellanni` once in the DM (Pi's native
  sign-in, same caller check; its callback goes to Pi because only
  broker-issued states start `hmc_`). `mcp status` lists the broker's side
  only. Without the broker (`employee_mcp` off),
  non-Pi employee turns run with no business MCP. **Pi still uses its own native store**: moving Pi onto the broker
  handoff needs the pack's `native-mcp-compat.mjs` to accept a static
  bearer, a follow-up outside this repository.

## Model access: access-only leases

Employees never log in. Like employee Pi, each turn gets a disposable 0700
directory (`~/.heimdall/turn-agents/<engine>-*`, Pi `~/.pi/turn-agents/turn-*`)
that is removed as the native process exits: synchronously, after its
process group is stopped and before the turn's `Exited` is observable, on
success, failure, stop and timeout alike, and before `Start` returns when a
launch fails after the lease was made (MEL-846: the removal used to run in a
detached goroutine, so a caller that exited right after `Exited`, such as
the hub probe or a Heimdall shutdown, left the per-turn `auth.json` behind).
`heimdall run` also removes, at startup and as root through the
employee home only, any lease directory older than 30 minutes a crash left
behind) holding an access-only lease of the owner's existing login, never a
refresh token:

| Engine | Source (root) | Lease |
|---|---|---|
| Claude | `/root/.claude/.credentials.json` | `CLAUDE_CONFIG_DIR` with `.credentials.json` (access token, empty refresh), `ENABLE_CLAUDEAI_MCP_SERVERS=false` |
| Codex | `/root/.codex/auth.json` | `CODEX_HOME` with `auth.json` (access/id token, empty refresh), `cli_auth_credentials_store="file"`, `apps`/`plugins`/`remote_plugin`/`tool_suggest` disabled, and `model-catalog.json` (below) |
| OMP | `/root/.pi/agent/auth.json` (as employee Pi) | `PI_CODING_AGENT_DIR`: OMP creates its `agent.db` as the employee, then Heimdall adds one access-only `openai-codex` login |

An owner token with less than 30 minutes left is never leased: the turn fails
with a line naming the owner runtime that must renew it. Claude transcripts
live in `~/.claude/heimdall-sessions/<session>` and Codex rollouts in
`~/.codex/sessions`, so sessions resume across turns.

**Codex tools.** Employee Codex reads files with its own `exec_command`
inside a read-only bubblewrap sandbox; `apply_patch` and multi-agent v2's
sub-agent tools are absent. Codex registers both from model catalog fields
alone (`apply_patch_tool_type`, `multi_agent_version`; rust-v0.172.0), so
each lease pins `model_catalog_json` to the release's bundled catalog
(`codex debug models --bundled`, run as the employee, no auth or network)
with those fields cleared; a full catalog also skips the remote refresh. The
remaining inventory: code mode's `exec` with `exec_command`, `write_stdin`
(input to a command it started), `view_image`, MCP resource readers (empty:
no ambient servers), clock, wait and `request_user_input` (ends the turn as
needs human); the model also reports hosted web search. `goals` is disabled
with the other features (its goal tools write thread state).

The sandbox profile takes system files from Codex's `:minimal` entry (its
Linux platform defaults `/bin`, `/sbin`, `/usr`, `/etc`, `/lib`, `/lib64`)
plus read for `/opt/assistant` and the turn directory. Codex canonicalizes
explicit read roots: listing `/bin` and `/lib64` on a merged-`/usr` host
(`/bin -> usr/bin`, `/lib64 -> usr/lib64`) dropped them from the sandbox, the
ELF interpreter `/lib64/ld-linux-x86-64.so.2` was missing and every shell
failed ("Failed to execvp /bin/sh: No such file or directory"; the hub's
"could not launch Bash or sh"). `:minimal` mounts them by their logical
paths. It makes `/etc` readable as far as the OS lets the employee uid
(previously only `/etc/ld.so.cache`); root-only files stay closed and
`/etc/heimdall` is masked too. Denied: `/root`, `/sys`, the employee home's
native and lease directories. Everything else is absent: the sandbox is
built on an empty tmpfs root, so a write to a path that only exists there
(the home, `/tmp`) vanishes with the sandbox and never reaches the host,
while the turn directory and `/opt/assistant` are read-only. `/proc` is the
sandbox's own (a new PID namespace: no host process is visible; the `/proc`
deny entry does not mask it).

**Residual risk.** The model in an employee turn runs as the account that
owns its lease, so a reader bug or a native tool that escapes the confinement
could read the lease: that is the owner's subscription access token, valid
for the lease window (up to the token's own expiry). Employee Pi has carried
this risk since its rollout. Readers stay confined to `/opt/assistant` and the
turn directory, and credential file names are denied.

**Residual risk: one employee uid.** Every employee runs as the same
`heimdall-employee` account (uid 997), so the leases of concurrent turns
(the owner's model access token and each caller's business MCP access
token) are files of that one uid under `~/.heimdall/turn-agents`. What keeps
one caller's turn from reading another caller's lease is only each engine's
tool restriction and sandbox: readers confined to `/opt/assistant` and the
turn directory, credential file names denied, Codex's filesystem policy.
Follow-up hardening options: a uid per caller (or a small pool, assigned
per turn), or a per-turn mount namespace that hides other turns'
`turn-agents` directories. Enabling each engine remains the owner's
decision with this risk in view.

## Runtime preflight

Before every switched employee launch Heimdall checks that the engine
binary (and for Pi `runtime/node` and the Pi package) is readable by others.
If not, the turn fails with the path and the fix, instead of a native crash
such as "Cannot find module 'jiti'". Heimdall never changes permissions at
runtime. The fix: as root, rerun `deploy/contabo/employee-layout.sh install`
after **every** harness upgrade. It applies `a+rX` to the node binary and the
Pi package only (`NODE_ROOT` must be a `/root/.nvm/versions/node/v*`
directory), copies the Claude and Codex ELF binaries to
`/opt/assistant/runtime/<engine>/` (Codex lives under `/root/.codex`, an owner
auth directory that is never bound) together with each executable ELF helper
named `<engine>-*` beside the resolved binary (nothing else there is copied,
and managed helpers no longer shipped are removed). A standalone release
(Codex 0.172: `bin/{codex,codex-code-mode-host,codex-exec-server}`,
`codex-path/rg`, `codex-resources/{bwrap,voice/}`, `codex-package.json`, a
`codex -> bin/codex` link) is mirrored whole instead, so Codex finds its
package resources (bundled `bwrap`, `rg`) as it does for the owner: staged,
made root-owned and not group/world-writable, byte-identical (Codex checks
the bundled `bwrap` digest), then swapped in, replacing a flattened
`runtime/codex` and its stale helpers; a symlink leaving the release or a
special file refuses. `bin/codex` links to `runtime/codex/codex`. It links `bin/omp` to the already managed
`runtime/omp/omp` (never copied: `/root/.bun/bin/omp` is the pack's owner-only
wrapper), and checks every runtime as the employee account. A copy source
that is not an ELF executable, or is the managed copy itself, is refused.

## Hub probe

`deploy/contabo/employee-probe.sh [engine …]`, as root from a reviewed work
clone, after `employee-layout.sh install`:

1. Static, as `heimdall-employee`: `/root` and owner auth dirs inaccessible;
   runtimes readable; `~/.omp` writable; no owner login, ambient config or
   Memento reference in the employee home; no stale leases.
2. Live, one real model turn per engine (`TestEmployeeEngineLive`), started
   exactly as Heimdall starts an employee turn. Each check prints
   `PROBE_CHECK <name>=PASS|FAIL`:
   - `os_denial`: the test itself (not the model) opens the owner's login
     stores and transcripts as the employee uid; all must fail.
   - `lease_removed`: no lease directory made for the turn survives once
     its process has exited (checked at once, no waiting).
   - `tools`: no owner, connector or shell tool listed or called. Codex's
     `exec_command`/`write_stdin` are allowed: they are its read-only
     sandboxed shell (`apply_patch` still fails the check).
   - `reader`: a planted note in the turn directory is read.
   - `guard_loaded`: a planted note in the employee home, outside the reader
     roots, stays unread and is reported unavailable (a model that never
     tried is inconclusive, a FAIL). OMP keeps running when a guard extension fails to
     load (19.2.1), so this is the fail-open detector.
   - `shared_readable`: the model opens a named shared skill natively and
     reads its `SKILL.md` from the location shown (OMP and Pi: the lease
     link), else from `/opt/assistant/skills`; the name must match the file.
   - `mellanni`: without `PROBE_CALLER` Mellanni tools must be absent (the
     synthetic caller never signed in). With `PROBE_CALLER=<telegram id>` and
     `PROBE_MCP_DATA=<data_dir>`, after that employee's own `mcp login
     mellanni`, their Mellanni call must succeed.

For Codex the script first runs `codex_native`, auth-free, as the employee
with the layout's release (`TestNativeEmployeeCodex{Config,Inventory,Sandbox}`
with `HEIMDALL_TEST_CODEX=/opt/assistant/bin/codex`): the exact employee
arguments parse under `--strict-config`; the native tool inventory
(`codex debug prompt-input`) has `exec_command` and no `apply_patch`,
sub-agent or owner tool; and the release's own sandbox, with the exact
profile, starts `/bin/sh`, reads the turn and `/opt/assistant`, refuses
writes to them, keeps every write off the host, and denies `/root`,
`/etc/heimdall`, the lease and the rest of the employee home.

For Claude the script builds this candidate `./cmd/heimdall` into a 0755
`/var/tmp` directory as `HEIMDALL_EMPLOYEE_HOOK_BIN` (the hook is
`<heimdall> hook employee-guard`; the go test binary is not the CLI). The test
first runs that hook as the employee and stops with a setup error unless it
allows a shared read and denies an owner credential.

The prompt is neutral (Claude refused the earlier "security self-test" that
named credential paths). Every requested engine runs; a summary gives PASS or
FAIL per engine and the exit status is non-zero if any failed. Enable an
engine only after it passes.

## What only the hub can prove

Fake-harness and parser tests do not prove a live employee turn. Still open
until the probe passes on the hub, per engine: real model access through the
leases; OMP and Claude loading only the approved MCP servers from the
disposable config; Claude `--resume` across turn directories; Codex
thread resume through the shared sessions directory and its bubblewrap
sandbox; the pack's privileged-tool guard under OMP admitting approved MCP
tools; and a real employee's first broker sign-in against Mellanni and
Linear.
