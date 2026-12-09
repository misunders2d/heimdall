# Employee native validation

Validate each installed employee engine on an isolated host with scratch
homes, a fake Slack employee and a test Mellanni instance. Give the fake
employee one AccessStore role. Use a throwaway signing key and a stubbed
business provider. An engine passes only if a live-turn fixture and a
scheduled-creator fixture both deliver the expected caller identity, the
allowed Mellanni tool returns data and an unentitled tool is refused.
Verify forged and expired tokens at the Mellanni HTTP endpoint.

For each engine check shared skill and turn-file reads, rejection of
owner or lease paths, and that shell and file writes are denied. For Claude
make an actual Mellanni call under `dontAsk` with the employee guard enabled.
For Codex attempt an `apply_patch` write and verify the fixture is unchanged.
For AGY make an actual Mellanni call and read a shared skill through the
lease's `config/skills` link. With `--agent heimdall-employee` and the hook
removed, check that the tool registry lacks `run_command`, `write_file`,
`edit_file`, `invoke_subagent`, `swarm`, `run_workflow` and `schedule`. This
agent is the primary fail-closed allowlist, as employee Claude's `--tools`.
With the hook in place, check that a read of `conversations/*.db`,
`list_resources`, `read_resource` and `manage_task` are denied. Capture the
ACP `kind` agy sends on a `call_mcp_tool` permission request. Check that no
`conversations/*.db` remains after the turn.
The old employee probe was removed. A missing MCP tool or empty result is a
failure.
