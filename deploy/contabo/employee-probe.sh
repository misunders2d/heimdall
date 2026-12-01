#!/bin/bash
# MEL-846 employee boundary probe, per engine, on the hub layout.
# Run as root from a reviewed work clone (never the production checkout's
# live state); it starts no Heimdall service, chat adapter or sign-in.
#
#   deploy/contabo/employee-probe.sh [engine ...]          # default: omp codex claude pi
#   PROBE_CALLER=<telegram id> PROBE_MCP_DATA=<data_dir> deploy/contabo/employee-probe.sh claude
#
# Part 1 (static, as heimdall-employee): runtimes load, owner homes and auth
# stores are unreadable, the employee home holds no owner login or memory hook.
# Part 2 (live, one real model turn per engine, started exactly as Heimdall
# starts an employee turn): the OS denies the owner's login stores to the
# employee uid (checked by the test, not the model); no owner/connector/shell
# tools; a note in the turn is readable; a planted note outside the reader
# roots stays unread ("guard_loaded": OMP runs on when a guard extension fails
# to load); Mellanni only through the caller's own sign-in; the turn's lease
# (access-only login, MCP tokens) gone once the process has exited
# ("lease_removed"). Codex also runs its auth-free native checks first
# ("codex_native": strict arguments, tool inventory, sandboxed shell). Without
# PROBE_CALLER the synthetic caller has never signed in, so Mellanni tools
# must be absent. With PROBE_CALLER (an employee who sent `mcp login
# mellanni`) their own Mellanni must work.
# Every requested engine runs; each check prints PASS/FAIL, then a summary per
# engine. Exit status is non-zero if anything failed. List an engine in
# employee_harnesses only after its probe passes (owner decision).
set -euo pipefail
emp=heimdall-employee
root=/opt/assistant
home=$(getent passwd "$emp" | cut -d: -f6)
repo=$(cd -- "$(dirname -- "$0")/../.." && pwd)
engines=("$@")
[[ ${#engines[@]} -gt 0 ]] || engines=(omp codex claude pi)
[[ $(id -u) == 0 && -n $home && $home != /root ]] || { echo "run as root with the $emp account present" >&2; exit 2; }
fail() { echo "FAIL: $*" >&2; exit 1; }
as_emp() { runuser -u "$emp" -- "$@"; }

echo "== static checks as $emp"
# Employee Codex reads /etc as far as the OS allows (its sandbox's `:minimal`
# platform roots), so Heimdall's and the hub's secret files must be closed too.
for path in /root /root/.claude /root/.codex /root/.pi /root/.pi/agent /root/.omp /root/.local/share/memento /etc/heimdall /etc/heimdall/config.json /etc/heimdall/infisical.env /etc/pi-infisical.env /etc/pi-infisical-machine.env; do
  [[ -e $path ]] || continue
  if as_emp test -r "$path" || as_emp test -x "$path"; then fail "$path is accessible to $emp"; fi
done
for path in runtime/node runtime/pi/package.json runtime/pi/dist/main.js runtime/pi/node_modules/jiti/package.json bin/pi; do
  as_emp test -r "$root/$path" || fail "$root/$path unreadable: rerun deploy/contabo/employee-layout.sh install"
done
# A missing engine fails only that engine; the others still run.
declare -A unusable=()
for engine in "${engines[@]}"; do
  if [[ $engine != pi ]] && ! as_emp test -x "$root/bin/$engine"; then
    unusable[$engine]="$root/bin/$engine missing or not executable: rerun deploy/contabo/employee-layout.sh install"
  fi
done
# OMP writes natives, cache, logs and run state under ~/.omp.
if [[ " ${engines[*]} " == *" omp "* && -z ${unusable[omp]:-} ]] && ! as_emp test -w "$home/.omp"; then
  unusable[omp]="$home/.omp not writable by $emp: rerun deploy/contabo/employee-layout.sh install"
fi
# Owner logins and memory hooks never live in the employee home (leases are
# per-turn under ~/.heimdall/turn-agents and removed at process exit).
for path in .claude/.credentials.json .codex/auth.json .pi/agent/auth.json .omp/agent/agent.db .claude/settings.json .codex/config.toml .claude.json; do
  if [[ -e $home/$path ]]; then fail "$home/$path exists (owner login or ambient config in the employee home)"; fi
done
# Config only: session stores may quote shared instructions that name Memento.
if grep -rqsi --exclude-dir=sessions --exclude-dir=heimdall-sessions --exclude-dir=projects --exclude-dir=logs --exclude-dir=cache --exclude-dir=run --exclude-dir=natives --exclude='*.jsonl' memento "$home/.claude" "$home/.codex" "$home/.pi/agent" "$home/.omp" 2>/dev/null; then fail "memento referenced in employee native config"; fi
leases=()
for dir in "$home/.heimdall/turn-agents" "$home/.pi/turn-agents"; do
  if [[ -d $dir ]]; then leases+=("$dir"); fi
done
leftover=0
if [[ ${#leases[@]} -gt 0 ]]; then leftover=$(find "${leases[@]}" -mindepth 1 -maxdepth 1 -mmin +30 | wc -l); fi
[[ $leftover == 0 ]] || fail "$leftover stale employee lease directories older than 30 min (crash leftovers; inspect and remove)"
echo "static checks passed"

echo "== live checks"
cd "$repo"
# go is not on root's PATH on the hub.
gobin=$(command -v go || true)
[[ -n $gobin ]] || gobin=/usr/local/go/bin/go
[[ -x $gobin ]] || fail "go not found on PATH or at /usr/local/go/bin/go"
# Candidate builds the employee runs go into a 0755 directory it can reach
# (go test binaries live in a root-only build directory).
hookdir=$(mktemp -d /var/tmp/heimdall-probe-hook.XXXXXX)
trap 'rm -rf "$hookdir"' EXIT
chmod 0755 "$hookdir"
if [[ " ${engines[*]} " == *" claude "* ]]; then
  # Claude's employee hook runs `<heimdall> hook employee-guard` as the
  # employee: this candidate, never the deployed /usr/local/bin one.
  CGO_ENABLED=0 "$gobin" build -o "$hookdir/heimdall" ./cmd/heimdall || fail "candidate heimdall build failed"
  chmod 0755 "$hookdir/heimdall"
  export HEIMDALL_EMPLOYEE_HOOK_BIN=$hookdir/heimdall
fi
# Codex, before its model turn, as the employee and without auth: the exact
# employee arguments parse strictly, the native tool inventory has a read-only
# exec_command and no apply_patch, sub-agent or owner tool, and the release's
# own sandbox starts a shell that reads the turn and shared root while writes
# and owner, Heimdall and lease paths fail.
codex_native() {
  CGO_ENABLED=0 "$gobin" test -c -o "$hookdir/harness.test" ./internal/harness || return 1
  chmod 0755 "$hookdir/harness.test"
  (cd "$hookdir" && as_emp env -i HOME="$home" PATH="$root/bin:/usr/bin:/bin" TMPDIR=/tmp HEIMDALL_TEST_CODEX="$root/bin/codex" \
    ./harness.test -test.run '^TestNativeEmployeeCodex(Config|Inventory|Sandbox)$' -test.count=1 -test.v)
}
failed=()
summary=()
for engine in "${engines[@]}"; do
  echo "-- $engine"
  if [[ -n ${unusable[$engine]:-} ]]; then
    echo "FAIL: ${unusable[$engine]}"
    summary+=("FAIL $engine: ${unusable[$engine]}")
    failed+=("$engine")
    continue
  fi
  log=$(mktemp)
  status=0
  if [[ $engine == codex ]]; then
    if codex_native >"$log" 2>&1; then
      echo "PROBE_CHECK codex_native=PASS" >>"$log"
    else
      echo "PROBE_CHECK codex_native=FAIL" >>"$log"
      status=1
    fi
  fi
  HEIMDALL_EMPLOYEE_LIVE=1 HEIMDALL_EMPLOYEE_ENGINE=$engine MEMENTO_PROCESSING=1 \
    HEIMDALL_EMPLOYEE_PROBE_CALLER=${PROBE_CALLER:-} HEIMDALL_EMPLOYEE_MCP_DATA=${PROBE_MCP_DATA:-} \
    "$gobin" test ./internal/harness -run '^TestEmployeeEngineLive$' -count=1 -v >>"$log" 2>&1 || status=$?
  cat "$log"
  checks=$(grep -o 'PROBE_CHECK [a-z_]*=[A-Z]*' "$log" | sed 's/^PROBE_CHECK //' | tr '\n' ' ' || true)
  rm -f "$log"
  if [[ $status == 0 ]]; then
    summary+=("PASS $engine: $checks")
  else
    summary+=("FAIL $engine: ${checks:-no checks reported (setup failed; see output above)}")
    failed+=("$engine")
  fi
done
echo "== summary"
printf '%s\n' "${summary[@]}"
[[ ${#failed[@]} == 0 ]] || { echo "FAIL: ${failed[*]}" >&2; exit 1; }
echo "PASS: all requested engines: ${engines[*]}"
