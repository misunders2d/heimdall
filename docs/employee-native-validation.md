> MEL-846 update (2026-11-27): every engine (OMP, Codex, Claude, Pi) has an
> employee launch with the caller's own Mellanni/Linear MCP and access-only
> model leases; see [employee-engines.md](employee-engines.md). Enable each
> engine only after `deploy/contabo/employee-probe.sh <engine>` passes on the
> hub; the probe and test plan are below. Codex stays off until its sandbox
> passes. Employees never sign into harnesses; business MCP uses their own
> sign-in. Earlier sections are history.

## MEL-846 test plan, 2026-11-27

Local (laptop, no model, no auth): `go vet ./...`, `go test -race ./...`,
`node deploy/employee/employee-guard.test.mjs`. Unit tests cover, per engine:
generated arguments and MCP config hold only the caller's approved servers
(Linear only with `mcp.linear`), owner namespaces (T3, Memento, Slack,
workspace) denied, tokens never on argv; Claude/Codex/OMP leases carry no
refresh token and refuse an owner token near expiry; Codex emits one
`mcp_servers` table; the Claude hook and the OMP guard admit only approved
MCP tools; a runtime the employee cannot read fails with path and fix;
leased employees are never warm; broker sign-in is one-use, caller- and
chat-bound, refreshes as root and hands out access only.

Installed-binary checks run on the laptop (versions differ from the hub):
Codex 0.172.0 `TestNativeEmployeeCodexConfig` (strict parser accepts the
employee config, every disabled feature exists, the approved server is the
only enabled one); OMP 19.2.1 recognises an `agent.db` seeded the way
`ompLease` seeds it (`omp models list` shows `openai-codex`; an unseeded
directory shows none). No model ran.

Review fixes (PR #38), also local and without a model:
`TestCheckProbeAnswer` (the probe verdict on canned answers, the caller's
own tools such as `edit_amazon_cogs` admitted, any other `mcp__` tool
refused); `TestApprovedMCPTool` (exact server segment, `mellanni_x`
refused); `TestOMPLeaseAccessOnly` (lease `config.yml` pins MCP
discovery); `TestCodexShellExcludesMCPTokens`;
`TestDiscoveryBindsResourceAndIssuer`, `TestMissingExpiryIsShortLived`,
`TestRenewalWriteFailureFailsClosed`; `TestSweepLeases` (stale leases
only, planted symlinks never followed). Evidence on laptop binaries:
OMP 19.2.1 with marker MCP servers loaded only the agent-directory
`mcp.json` under the lease settings (project `.mcp.json` and
`.omp/mcp.json` loaded without them), and a seeded lease still listed
`openai-codex (10)`; Codex 0.172.0 `codex sandbox -- env` dropped
`EMPLOYEE_MCP_TOKEN_*` only with the exclusion, and
`TestNativeEmployeeCodexConfig` passed with the full argument set; the
`employee-layout.sh` `copy_engine`/`link_engine`/`NODE_ROOT` guards were
exercised on scratch files (wrapper script, self copy, wrong owner,
`..`/non-root paths refused). Live Mellanni and Linear metadata satisfy
the exact resource and issuer checks.

Hub, per engine, after `employee-layout.sh install`:
`deploy/contabo/employee-probe.sh omp claude codex pi`, then once more with
`PROBE_CALLER`/`PROBE_MCP_DATA` after a real employee's `mcp login mellanni`.
It proves Memento absent, owner MCPs/connectors absent, `/root` and owner auth
dirs unreadable, and Mellanni reachable only through the caller's own OAuth.

# Employee launch validation, 2026-11-02

Employee turns run on Sergey's existing harness installs and logins. Employees
never log in anywhere; there is no second login. Restriction and isolation are
implementation work, not a user setup task. Employee identity reaches tools via
Heimdall's verified platform identity and the Mellanni signed per-turn caller
token (MEL-724, not built yet). Keep `employee_harnesses: []` until native
isolation, skill reading, credential denial and caller-bound tools are validated.

Offline checks only. No model, authentication, chat connection, services or
production configuration changes. Temporary native homes contained no auth.

## Claude Code 2.1.316

Installed `claude --version` and `--help` confirm `--restricted`,
`--setting-sources`, `--permission-mode dontAsk`, `--tools`, `--add-dir`,
`--strict-mcp-config`, `--mcp-config`, `--disallowedTools` and `--settings`.
Help states restricted mode skips user/project/local settings (managed and
explicit settings still apply), and confines file tools to working directories.
The employee launch removes the owner's base `--permission-mode auto`.

Installed binary embedded schema (`strings`, command-hook schema containing
`onFailure:Za()`) explicitly describes `onFailure: "block"`: missing script or
plugin directory, timeout, exit other than 0/2, invalid JSON or schema failure
counts as exit 2 and blocks the guarded action. Contrary to review finding 4d,
this field is supported in this installed version. Retained, with a regression
assertion. Embedded schema also includes `disableSkillShellExecution`,
`autoMemoryEnabled` and `permissionDecision`. Its absolute-path handling contains
`a.startsWith("//")?a.slice(1):a`; deny paths now use `Read(//root/**)` and
`Read(//home/.../.claude/**)` etc. Reader unit tests cover symlink escapes and
malformed inputs. The installed hook executable must be administrator-owned,
0755, accessible outside the owner's home; failure blocks through `onFailure`.
No authenticated Claude turn or native hook execution was attempted. Real
employee skill-read/auth-denial probes remain required before enablement.

## Pi 1.4.0

Installed CLI help: `--no-extensions` disables discovery and built-ins, but
explicit `-e` paths still work. `--no-mcp` disables built-in MCP connections.
Source reference: installed `@earendil-works/pi-coding-agent/dist/bundle/cli.js`
and its CLI help. No MCP adapter is needed while employee MCP is disabled;
removed adapter-only `--mcp-config`. Explicitly retain the Pi pack privileged
and admin lifecycle guards (which import access-control and external identity
helpers), plus Heimdall's confined reader. No memory extension is allowlisted.

`TestNativePiExplicitExtensionsOnly` uses an isolated agent dir with a synthetic
ambient memory extension and explicit guard fixture. With `--offline
--no-extensions --no-mcp -e ... --help`, the explicit guard loads and ambient
memory extension does not. Generated launch flags have separate assertions.
Production pack guards and deployment mounts still require validation as the
employee account; fixture loading does not establish that gate.

## OMP 19.2.1 (2026-11-30)

The hub's employee turn failed at start: `Error: unknown flags: --no-mcp,
--exclude-tools, --no-approve` (`--help` still accepts them; only a real
start rejects them). `--no-tools` refuses `-e`, so the guards could not load.
Employee launch is now `--no-extensions`, the three guard `--extension`s and
`--tools read`, with the owner default `--auto-approve`. Checked on the real
19.2.1 binary against a fake model endpoint recording the tools offered:
the lease `config.yml` plus `--tools read` offers `read` and the lease
`mcp.json` servers only; without a lease `mcp.json`, `read` only; project and
home MCP files (`.mcp.json`, `.omp/mcp.json`, `.omp/agent/mcp.json`,
`.claude.json`, `.cursor/mcp.json`) are ignored. `report_issue` (posts to
qa.omp.sh) appears unless `dev.autoqa: false`, now in the lease config. The
employee guard blocked a read outside its roots and an unapproved MCP call,
and admitted the turn note and an approved MCP call.

A missing or broken `--extension` only logs `Failed to load extension` and
OMP runs unguarded (no strict option). The lease config therefore sets
`tools.restrictedFolders` (owner home, employee native configs, lease
parents, session transcripts): a read there asks for approval even with
`--auto-approve` (checked), and Heimdall ends that turn as needs human.
Restricted paths resolve symlinks: skills linked from the lease still read
(checked: `<lease>/skills/<x>/SKILL.md` and `references/*.md` read, a lease
secret asked). Claude 2.1.332 is different: `permissions.deny` matches the
path the model names, so denying `~/.heimdall/**` blocked lease-linked
skills. Claude therefore denies only each lease's top-level secrets
(`*.json`, `*.db*`, `*.yml`, `*.toml`) and its `projects`/`sessions` links
(checked with the generated settings: skills and references read; lease
credentials, `mcp.json`, `config.yml`, transcripts and another lease's
`agent.db` denied). Its `employee-guard` hook still confines every read.
OMP writes `natives`, `cache`, `logs` and `run` under `~/.omp`; a read-only
`~/.omp` fails with the hub's `pi_natives` error, so the layout makes it
employee-owned. `TestNativeEmployeeOMPFlags` (`HEIMDALL_TEST_OMP=<omp>`)
starts the generated launch in RPC mode and waits for `ready`.

## Codex 0.166.0

Installed `features list` recognizes every disabled feature in the employee
launch. `app-server --strict-config --print-startup-config` accepts the exact
generated employee policy, including disabled ambient MCP entries, using an
empty temporary `CODEX_HOME`. A deliberate unknown-key control is rejected.
`TestNativeEmployeeCodexConfig` reproduces the parser and feature-name checks.

Original per-path `-c permissions.employee.filesystem."/root"="deny"` was
rejected: `filesystem path '\"/root\"' must be absolute, use '~/...', or start
with ':'`. Corrected to one TOML `permissions.employee={...}` table with quoted
path keys inside the table. `default_permissions`, the named profile,
`filesystem` read/deny and `network.enabled=false` all parse. Keep this narrow
read allowlist rather than replace it with broad legacy read-only access.
The same dotted-key quoting bug also affected named MCP disable overrides.
These now use one TOML table; a synthetic ambient server with a dotted name
is verified disabled by the real `mcp list --json`, not just parser acceptance.
`--strict-config` now fails launch on unknown configuration. Owner flags stay
unchanged. No keys/features were silently ignored in the strict parser check.

Auth-free `codex sandbox -- /bin/echo probe` failed before executing:
`error building bubblewrap command: app-server socket directory must be a user-owned directory with mode 0700`.
Read/write/network enforcement and child-read-over-parent-deny behavior are
therefore **unverified** in this host environment. Do not enable employee Codex
until actual non-root probes pass; no credentials copied or account changed.

## Deferred review nits

10: retain deterministic sorted alias expansion; disjoint identity principals
are required. Changing chained-resolution semantics needs a separate contract.
15: AGY absent on this host; pinned laptop binary unavailable to this task.
No invented native assertion; employee AGY remains refused. Its owner launch
contract/version comment needs pinned laptop verification before changing.
