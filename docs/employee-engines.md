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
   `employee_harnesses`. Supported values are `claude`, `omp`, `codex`
   and `pi`.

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
