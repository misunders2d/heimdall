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
the turn directory and one approved server's cached tool schema. A schema
read must be exactly `<lease>/antigravity-cli/mcp/<server>/<name>.json`, a
regular file reached through no symlink. The guard allows `search_web` and
`call_mcp_tool` on an approved server. It denies `list_resources`,
`read_resource`, `manage_task`, input with duplicate keys and everything
else. The ACP bridge then rejects every `session/request_permission`
except one unambiguous `call_mcp_tool` on an approved server, asked in this
turn's conversation while its prompt runs. That request needs matching
`args` and `rawInput` with no duplicate keys, an open status and exactly
one `allow_once` option. The turn is marked ready before the `allow_once`
is sent, so a fallback never re-runs an approved call. The accepted ACP
`kind` values for that call (`""`, `other`, `execute`, `fetch`) have not
been checked on a live request.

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
scratch. If the server rotated the refresh token, the renewed login replaces
the owner's file through a 0600 temp file and a rename. This happens only
while the owner's file is still the one renewed from; otherwise the launch
is refused. Root memory caches only the access token, its type and expiry,
keyed by the refresh token's hash, never the refresh token itself. One
renewal serves every turn until it is short too. A turn re-reads the
owner's file and the clock after it waits for the renewal lock. The launch
is refused if the token is still short.

The lease also holds `settings.json` with
`toolPermission: "request-review"` and a link to the shared skills. The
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
  `--sandbox`) was not probed separately.
