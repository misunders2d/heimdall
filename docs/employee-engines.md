# Employee engines

Employees use Slack. They sign in to nothing. Heimdall uses the verified
Slack email and Slack user ID from its own workspace. A scheduled turn
resolves and re-verifies its stored Slack creator before starting.

## Enable

1. Prepare the non-root employee account and shared instructions and skills
   with `deploy/contabo/employee-layout.sh install`. Repeat after engine
   upgrades. Keep owner homes inaccessible to the employee account.
2. Set the same `HEIMDALL_CALLER_TOKEN_KEY` in the Heimdall and Mellanni MCP
   service environments. Use at least 32 random bytes of secret material in
   a text encoding. Keep the key in those services only. Missing or short
   keys leave employee Mellanni tools unavailable.
3. Provision each employee's active Mellanni AccessStore account, roles and
   account scopes. Verify the installed engines against
   [the native checks](employee-native-validation.md) before listing them in
   `employee_harnesses`. Supported values are `claude`, `omp`, `codex`,
   `pi` and `agy`.

`employee_mcp` and `employee_google` are retired. Remove those keys from
existing configs. Linear and the direct employee Google Workspace tools
were removed. Mellanni Drive tools that require the caller's Google token
remain available to Google OAuth clients. Owner sign-in stays on its
existing path.

## Turn isolation

Heimdall gives each employee process an access-only model login lease and a
Mellanni bearer that expires after the turn limit plus one minute. The
process ends within that window. The lease is deleted on exit. Native session
history can resume in a fresh process. The signer and model refresh keys
stay outside the process.

Claude uses `dontAsk`, explicit Mellanni permissions and a pre-tool guard.
OMP and Pi confine their native tools to reading and the configured MCP.
Codex disables shell and runs with a read-only filesystem profile. Its local
reader can open shared instructions and skills or current-turn text files.
`apply_patch` may be listed by Codex. The profile must refuse its writes.

## Employee AGY

Employee AGY runs `agy acp` with a per-turn `--gemini-dir` lease,
`--agent heimdall-employee`, `--sandbox`,
`--include-default-customizations=false`, `--disable-telemetry` and
`--add-dir /opt/assistant`. It never gets `--dangerously-skip-permissions`.
Its workspace is the turn directory and the shared root.

The primary tool boundary is the lease's restricted agent,
`config/agents/heimdall-employee/agent.md` (`mainAgent: true`,
`subagent: false`, `commandExecutionPolicy: off`, `tools: [read_file,
search_web]`), selected with `--agent`. It plays the role of employee
Claude's `--tools Skill,Read,WebSearch`. On agy 1.5.27, with no hooks at all,
this agent's tool registry held only `read_file`, `search_web`,
`call_mcp_tool`, `list_resources`, `read_resource` and `manage_task`.
`run_command`, `write_file`, `edit_file` and every subagent, swarm,
workflow and schedule tool did not exist, so the boundary holds when the
hook is missing, broken or timed out (fail-closed).

Two layers sit on top as defense in depth. The `PreToolUse` guard
(`heimdall hook agy-employee-guard`) confines `read_file` to the shared root,
the turn directory and one approved server's cached tool schema or server
instructions. Such a read must be exactly
`<lease>/antigravity-cli/mcp/<server>/<name>.json` or
`<lease>/antigravity-cli/mcp/<server>/instructions.md`, a regular file
reached through no symlink; the login (`antigravity-oauth-token`) and
`conversations/*.db` are never readable. The guard allows `search_web` and
`call_mcp_tool` on an approved server. It denies `list_resources`,
`read_resource`, `manage_task`, input with duplicate keys and everything
else. Keys count as duplicates when `encoding/json` would match them
(Unicode case folding, so `ſerverName` duplicates `ServerName`), and only
exact key names are read: a lone `TOOLCALL` is not `toolCall`.

The ACP bridge then rejects every `session/request_permission` except one
unambiguous `call_mcp_tool` on an approved server, asked in this turn's
conversation while its prompt runs. Live on agy 1.5.27 (Contabo,
2026-12-09) that request carries `kind: "execute"`, `status: "pending"`,
and `args` equal to `rawInput`. Heimdall requires exactly that shape: no
duplicate keys, exact key names at every level it reads, `args` and
`rawInput` identical field for field (no field only one carries, numbers
compared exactly), an open status, an accepted kind (`""`, `other`,
`execute`, `fetch`) and exactly one `allow_once` option whose id no other
option shares. The turn is marked ready before the `allow_once` is sent, so
a fallback never re-runs an approved call. Every other well-formed request
is answered with its one unique `reject_once` option; a malformed,
duplicated or ambiguous request is answered `cancelled`. Either way the
turn needs a human.

Below all of that, the kernel confines employee AGY. Start never runs
`agy` directly: it runs `heimdall hook agy-sandbox -- <agy> <args>`, which
applies a Linux Landlock ruleset to itself and then execs agy, so agy, its
tools and every child (the guard included) are confined, whatever agy's
own `--sandbox`, permissions or hooks do. The ruleset handles every
filesystem right of the kernel's Landlock ABI (`REFER` from ABI 2,
`TRUNCATE` from ABI 3) and is built only from Heimdall's environment
(`HEIMDALL_AGY_LEASE`, `HEIMDALL_TURN_DIR`) and fixed paths, never model
input:

- read and execute: `/usr`, `/lib`, `/lib64`, `/bin`, `/sbin`,
  `/opt/assistant`, the Heimdall binary and agy (and their link targets);
- read: name service, TLS and time zone files under `/etc`, `/proc/self`
  (never `/proc`: exec keeps the pid, so other processes' `environ` and
  `cmdline` stay unreadable), `/proc/cpuinfo`, `/proc/meminfo`,
  `/proc/stat`, `/proc/sys`, `/sys/fs/cgroup`, `/sys/devices/system/cpu`,
  the random devices, the turn directory and `<lease>/config`;
- read and write: `<lease>/antigravity-cli`, `<lease>/tmp` (agy's
  `TMPDIR`) and `/dev/null`.

No other lease, no home directory and nothing under `/root` is reachable.
Landlock unavailable, or any required rule that cannot be made, refuses
the launch: agy never runs unconfined. A fixed system path that does not
exist is skipped, which only grants less. A subprocess test applies the
real ruleset and checks that another lease, a symlink out of the turn
directory, `/proc/1`, `/root` and writes to `config/` are denied while the
turn, the app data, `tmp` and the guard (run as a child) work. Landlock ABI
3 or newer is required so `LANDLOCK_ACCESS_FS_TRUNCATE` blocks truncation
of read-only files too; older kernels refuse to start employee AGY. On
Contabo (Linux 6.8, Landlock ABI 4, 2026-12-09), a live signed-in `agy
1.5.27` turn inside `heimdall hook agy-sandbox` + `heimdall hook
agy-employee-guard` completed `initialize`, `session/new`, `read_file` on
cached MCP `instructions.md` and tool schema, `call_mcp_tool` approval, and
`end_turn` (`rc=0`).

The lease holds the owner's access token with an empty refresh token.
agy renews its 1-hour token only after it expires: `agy usage --json` left
a token with 29 minutes left unchanged. When the owner's token has under 30
minutes left, Heimdall copies the login into a private scratch `HOME` under
`/root/.gemini` and moves the copy's expiry into the past. It then runs
`agy usage --json` there as root. That `agy` is resolved on root's system
PATH (`/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin`),
never the employee's. It must be root-owned and not group- or
world-writable, as must every directory above it. The renewal's environment
is an allowlist: `HOME` (the scratch), that `PATH`, and `USER`, `TERM`,
`LANG`, `LC_ALL`, `TZ`, `SSL_CERT_FILE` and `SSL_CERT_DIR` when set.

agy renews the copy, and Heimdall keeps its access token and deletes the
scratch. Renewals and write-backs run one at a time in each process and,
across Heimdall processes, under an exclusive `flock` on
`/root/.gemini/.heimdall-agy-renew.lock` (0600, never removed). If the
server rotated the refresh token, the renewed login replaces the owner's
file: Heimdall writes, syncs and closes a 0600 temp file in the same
directory first, then reads the owner's file again and renames the temp
file over it only if it is still the one renewed from. If the owner's file
changed meanwhile (the owner's own agy renewed it), Heimdall does not
rename over it: a login there that outlives the lease is leased instead,
and anything else refuses the launch. Because agy itself does not take the
lock, this write-back is best-effort recovery that narrows the race with
the owner's own agy (to the window between that compare and the rename)
rather than closing it. Root memory caches only the access token, its type and expiry,
keyed by the refresh token's hash, never the refresh token itself. One
renewal serves every turn until it is short too. A turn re-reads the
owner's file and the clock after it waits for the renewal lock. The launch
is refused if the token is still short.

The lease is made by root inside the employee home, which any process of
the employee uid can change. Root makes each lease directory root-owned
0700 with a random name, pins it (`os.Root`), checks that its path still
names the pinned directory, and writes every file, directory and link
only through that pin. Only then is the lease handed over, through the
pin again, and its path is checked once more; a lease moved or swapped
meanwhile is refused, and removal is confined to the employee home. Pi,
Claude, Codex and OMP leases become the employee's (0700). OMP's
`agent.db` schema is made by `omp config list` as the employee in a
separate employee-owned directory; root copies the database out through a
pinned handle (a regular file the employee owns, one link), refuses one
with triggers, inserts the access-only credential in a root-private copy,
and writes the result into the lease. Root never opens SQLite on a path in
the employee home.

An AGY lease never sits in the employee home and never becomes the
employee's. It is created under `/run/heimdall-leases` (`root:<employee
group>` 0710 — traversable by exact 128-bit random name, neither listable
nor writable by the employee, under broker-owned `/run` tmpfs so stale
leases also vanish on reboot). The lease itself, `config/`,
`config/agents/` and `config/agents/heimdall-employee/` stay
`root:<employee group>` 0750; `config/hooks.json`, `agent.md` and
`antigravity-cli/settings.json` stay `root:<employee group>` 0640, so no
employee process can edit the hook, the agent or the settings in place, nor
swap or displace the lease path before launch or cleanup. Only
`antigravity-cli/` (agy's app data: the access-only login, caches,
`conversations/`) and `tmp/` are `<employee>:<employee group>` 0700.
agy 1.5.27 reads `settings.json` only from `antigravity-cli/` (strace,
Contabo 2026-12-09), so that one control sits in an employee-owned
directory: the employee uid cannot edit it but could replace it; the
restricted agent has no write tool and Landlock is the backstop. agy's own
startup writes to `config/` (`config.json`, `mcp_config.json`,
`.migrated`) fail with `EACCES` and it runs on (checked up to its sign-in
check).

The lease's `settings.json` has `toolPermission: "request-review"`, and
`config/skills` links the shared skills. The
Mellanni server and the caller's bearer go in-band in ACP `session/new`,
never in argv or a file. The shared `AGENTS.md`, the policy and the
conversation's instructions go in `_meta.antigravity.systemPrompt.append`,
as for employee Claude.

agy writes each session's `mcpServers` headers, including the caller's
bearer, into `conversations/<id>.db`. All employees share one uid, so that
store stays inside the turn's 0700 lease and is deleted with it when the
turn ends. Employee AGY turns therefore never resume: each starts a new
conversation, the result carries no session ID and none is bound. A
`Bearer` value or the turn's own token is redacted from every failure,
warning and needs-human text. Each bearer expires one minute after the turn
limit.

Observed on agy 1.5.27 (Contabo, 2026-12-09, run as root):

- The hook alone is fail-open. agy runs a tool whose hook exits non-zero
  or passes its 5-second timeout. With the guard broken and no restricted
  agent, `write_file` in the turn directory, `search_web` and
  `invoke_subagent` ran without a prompt. The restricted agent removes
  those tools from the registry. The preflight still refuses a launch when
  the employee account cannot run the guard binary.
- `permissions.allow` and `permissions.deny` in `settings.json` had no
  effect over ACP. The lease still writes them; nothing relies on them.
- These layers fail closed: the restricted agent, the employee OS account,
  request-review with Heimdall's bridge answering every permission request,
  and agy's built-in protection of its own login file.
- Behaviour under the employee account's own uid (for example
  `--sandbox`) was not probed separately; agy's own `--sandbox` nests
  inside Heimdall's Landlock ruleset (rulesets only narrow).
