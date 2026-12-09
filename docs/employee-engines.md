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
`--sandbox`, `--include-default-customizations=false`,
`--disable-telemetry` and `--add-dir /opt/assistant`. It never gets
`--dangerously-skip-permissions`. Its workspace is the turn directory and
the shared root.

The lease holds the owner's access token with an empty refresh token.
agy renews its 1-hour token only after it expires: `agy usage --json` left
a token with 29 minutes left unchanged. When the owner's token has under 30
minutes left, Heimdall copies the login into a private scratch `HOME` under
`/root/.gemini`, moves the copy's expiry into the past and runs
`agy usage --json` there as root. agy renews the copy, Heimdall keeps the
access token and deletes the scratch. The owner's file is never written,
and the refresh token came back unchanged. One renewal serves every turn
until it is short too. The launch is refused if the token is still short. The lease also holds `settings.json` with
`toolPermission: "request-review"`, a `PreToolUse` guard (`heimdall hook
agy-employee-guard`) and a link to the shared skills. The Mellanni server
and the caller's bearer go in-band in ACP `session/new` or
`session/resume`, never in argv or a file. The shared `AGENTS.md`, the
policy and the conversation's instructions go in
`_meta.antigravity.systemPrompt.append`, as for employee Claude.

agy writes each session's `mcpServers` headers into
`conversations/<id>.db`. That store lives in the employee home under
`.gemini/heimdall-conversations`, outside the lease, so `session/resume`
works. Every employee reader is confined to the shared root and its turn
directory (Claude also denies `.gemini` and the lease parents by path), so
no employee reads the store or an old bearer. Each bearer expires one minute after the turn limit.

Observed on agy 1.5.27 (Contabo, 2026-12-09, run as root):

- The guard is fail-open. agy runs a tool whose hook exits non-zero or
  passes its 5-second timeout. With the guard broken, `write_file` in the
  turn directory, `search_web` and `invoke_subagent` ran without a prompt.
  The preflight refuses a launch when the employee account cannot run the
  guard binary.
- `permissions.allow` and `permissions.deny` in `settings.json` had no
  effect over ACP. The lease still writes them; nothing relies on them.
- These layers fail closed: the employee OS account, request-review with
  Heimdall's bridge answering every permission request, and agy's built-in
  protection of its own login file. Commands, reads outside the workspace
  (including `conversations/*.db`) and every MCP call ask for permission.
  The bridge allows only a `call_mcp_tool` on an approved server in the
  turn's own conversation. It rejects everything else, and the turn then
  needs a human.
- Behaviour under the employee account's own uid (for example
  `--sandbox`) was not probed separately.

