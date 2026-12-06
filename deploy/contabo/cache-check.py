#!/usr/bin/env python3
"""Live prompt-cache gate for one engine (release check, not CI).

Owner, 2026-12-06: "cache miss is unacceptable". Runs two warm turns through
`heimdall local` on one engine (scratch config and data in SCRATCH, scheduler
on, MEMENTO_PROCESSING=1) and checks, from the engine's own session record:

  - turn 2's first model request read the cache (cacheRead /
    cache_read_input_tokens / cached_input_tokens / cache_read_tokens):
    what turn 1 already read plus at least 90% of the rest of turn 1's
    prompt. The vendor's own prefix (cached on any first turn) alone must
    not pass;
  - the stored user prompt is the person's text only (pi, claude, codex;
    omp and agy carry Heimdall's frame in the prompt by design);
  - turn 2 still saw the scheduling rules (it proposed the reminder job).

Prints metrics only, never message content. Exit 0 pass, 1 fail, 2 setup.

    cache-check.py HEIMDALL_BIN ENGINE SCRATCH_DIR [TIMEOUT_SECONDS]

Usage comes from the engine's own session record in the user's home (Pi
and OMP under ~/.local/state/heimdall, Claude under CLAUDE_CONFIG_DIR or
~/.claude, Codex under CODEX_HOME or ~/.codex; more roots, colon-separated,
in CACHE_CHECK_ROOTS) and, for AGY (no readable record), from its own
stream-json result events, copied by a shim in SCRATCH put first on the
owner's PATH. Heimdall keeps native session records as for any turn;
SCRATCH is the caller's to remove. Standard library only.
"""
import glob
import json
import os
import shutil
import sqlite3
import subprocess
import sys
import threading
import time

TURNS = ["Say hello in one short sentence.", "Remind me tomorrow at 9:00 UTC to stretch."]
HOME = os.path.expanduser("~")


def drive(binary, engine, work, limit):
    owner = {"user": os.environ.get("USER") or os.getlogin(), "dir": work}
    if engine == "agy":
        real = shutil.which("agy")
        if not real:
            raise SystemExit(f"{engine}: skipped (not installed)")
        shim = os.path.join(work, "shim")
        os.makedirs(shim, mode=0o700, exist_ok=True)
        with open(os.path.join(shim, "agy"), "w") as f:
            f.write(f"#!/usr/bin/env bash\nset -o pipefail\n{json.dumps(real)} \"$@\" | tee -a {json.dumps(work + '/agy-events.jsonl')}\n")
        os.chmod(os.path.join(shim, "agy"), 0o700)
        owner["path"] = shim + os.pathsep + os.environ.get("PATH", "")
    cfg = {
        "data_dir": work + "/data", "mode": "corporate", "standalone_access": True,
        "owners": ["local:owner"], "harness_order": [engine], "max_parallel": 2,
        "run_as": {"owner": owner, "employee": {"user": "nobody"}},
        "scheduler": {"enabled": True, "default_tz": "UTC", "max_concurrent": 1},
    }
    with open(work + "/config.json", "w") as f:
        json.dump(cfg, f)
    env = dict(os.environ, MEMENTO_PROCESSING="1")
    env.pop("ADMIN_USER_IDS", None)
    for k in list(env):
        if k.startswith("HEIMDALL_"):
            env.pop(k)
    with open(work + "/err", "w") as err:
        p = subprocess.Popen([binary, "local", "-config", work + "/config.json", "-as", "owner"],
                             stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=err, text=True, env=env)
    lines = []

    def read():
        for line in p.stdout:
            lines.append((time.time(), line))

    threading.Thread(target=read, daemon=True).start()
    replied = []
    for text in TURNS:
        n, start = len(lines), time.time()
        p.stdin.write(text + "\n")
        p.stdin.flush()
        ok = False
        while time.time() - start < limit:
            time.sleep(0.5)
            new = lines[n:]
            # A reply block, then 8 s of quiet (a job card follows the answer).
            if any(l.startswith("── ") for _, l in new) and time.time() - new[-1][0] > 8:
                ok = True
                break
        replied.append(ok)
        if not ok:
            break
    p.stdin.close()
    try:
        p.wait(120)
    except subprocess.TimeoutExpired:
        p.kill()
    return replied, "".join(l for _, l in lines)


def text_of(content):
    if isinstance(content, str):
        return content
    return "".join(p.get("text", "") for p in content or [] if isinstance(p, dict) and p.get("type") in ("text", "input_text", "output_text"))


def find(suffix, roots):
    for root in roots:
        for dp, _, files in os.walk(root):
            for f in files:
                if f.endswith(suffix):
                    return os.path.join(dp, f)
    return None


def native_id(work, engine):
    c = sqlite3.connect(work + "/data/heimdall.db")
    row = c.execute("SELECT native_id FROM sessions WHERE harness=?", (engine,)).fetchone()
    return row[0] if row else None


def turns_pi(engine, sid):
    """[(prompt, [usage], answer, patched sections before this turn)]"""
    turns, patch, early, system = [], [], [], False
    for f in sorted(glob.glob(f"{HOME}/.local/state/heimdall/sessions/{engine}/{sid}/*.jsonl")):
        for line in open(f):
            e = json.loads(line)
            if e.get("type") == "custom_message" and not system:
                # An extension's message stored ahead of the leading system
                # message: Pi sends it first on turn 1 only (prefix change).
                early.append("custom message " + str(e.get("customType")) + " before the system prompt")
            if e.get("type") != "message":
                continue
            if e["message"].get("role") == "system":
                system = True
            m = e["message"]
            role = m.get("role")
            if role == "system" and turns:
                patch += list((m.get("sections") or {}).keys())
            elif role == "user":
                turns.append([text_of(m.get("content")), [], "", early + ["system prompt patch: " + k for k in patch]])
                patch, early = [], []
            elif role == "assistant" and turns:
                u = m.get("usage") or {}
                turns[-1][1].append((u.get("input"), u.get("cacheRead"), u.get("cacheWrite")))
                turns[-1][2] += text_of(m.get("content"))
    return turns


def roots(env, default):
    extra = [p for p in os.environ.get("CACHE_CHECK_ROOTS", "").split(os.pathsep) if p]
    return [p for p in [os.environ.get(env), default] + extra if p and os.path.isdir(p)]


def turns_claude(sid):
    roots_ = roots("CLAUDE_CONFIG_DIR", HOME + "/.claude")
    path = find(sid + ".jsonl", roots_)
    if not path:
        return None
    turns, seen = [], set()
    for line in open(path):
        e = json.loads(line)
        m = e.get("message") or {}
        content = m.get("content")
        if e.get("type") == "attachment" and len(turns) > 1:
            kind = (e.get("attachment") or {}).get("type")
            if kind in ("deferred_tools_delta", "mcp_instructions_delta") and kind + " (MCP servers connected after turn 1)" not in turns[-1][3]:
                # Claude's tool set changed: MCP servers connected late.
                turns[-1][3].append(kind + " (MCP servers connected after turn 1)")
        if e.get("type") == "user" and not e.get("isMeta"):
            if isinstance(content, list) and any(isinstance(p, dict) and p.get("type") == "tool_result" for p in content):
                continue
            turns.append([text_of(content), [], "", []])
        elif e.get("type") == "assistant" and turns:
            if m.get("id") not in seen:
                seen.add(m.get("id"))
                u = m.get("usage") or {}
                turns[-1][1].append((u.get("input_tokens"), u.get("cache_read_input_tokens"), u.get("cache_creation_input_tokens")))
            turns[-1][2] += text_of(content)
    return turns


def turns_codex(sid):
    path = find(sid + ".jsonl", roots("CODEX_HOME", HOME + "/.codex"))
    if not path:
        return None
    turns, users, current = [], [], None
    for line in open(path):
        e = json.loads(line)
        p = e.get("payload") or {}
        if e.get("type") == "response_item" and p.get("type") == "message":
            if p.get("role") == "user":
                users.append(text_of(p.get("content")))
            elif p.get("role") == "assistant" and turns:
                turns[-1][2] += text_of(p.get("content"))
        elif e.get("type") == "token_usage_record":
            u = p.get("usage") or {}
            if p.get("turn_id") != current:
                current = p.get("turn_id")
                turns.append([users[-1] if users else "", [], "", []])
            turns[-1][1].append((u.get("input_tokens"), u.get("cached_input_tokens"), u.get("cache_write_input_tokens")))
    for t in turns:
        t.append(users)
    return turns


def turns_agy(work):
    """AGY's own result events, as the shim copied them (one per turn).

    AGY's usage is cumulative for the conversation (num_turns counts up), so a
    turn's own usage is the difference from the previous result."""
    turns, prev = [], (0, 0)
    try:
        lines = open(work + "/agy-events.jsonl").read().splitlines()
    except OSError:
        return None
    for line in lines:
        try:
            e = json.loads(line)
        except ValueError:
            continue
        if e.get("event") == "result":
            r = e.get("result") or {}
            u = r.get("usage") or {}
            cur = (u.get("input_tokens") or 0, u.get("cache_read_tokens") or 0)
            turns.append(["", [(cur[0] - prev[0], cur[1] - prev[1], None)], r.get("response") or "", []])
            prev = cur
    return turns


def main():
    if len(sys.argv) < 4:
        print(__doc__.strip().splitlines()[0], file=sys.stderr)
        return 2
    binary, engine, work = sys.argv[1], sys.argv[2], sys.argv[3]
    limit = int(sys.argv[4]) if len(sys.argv) > 4 else 300
    os.makedirs(work, mode=0o700, exist_ok=True)
    replied, out = drive(binary, engine, work, limit)
    if not all(replied) or len(replied) < 2:
        print(f"{engine}: fail (turn {len(replied)} got no reply within {limit}s)")
        return 1
    sid = native_id(work, engine)
    if not sid:
        print(f"{engine}: fail (no native session recorded)")
        return 1
    turns = {"pi": lambda: turns_pi("pi", sid), "omp": lambda: turns_pi("omp", sid), "claude": lambda: turns_claude(sid),
             "codex": lambda: turns_codex(sid), "agy": lambda: turns_agy(work)}[engine]()
    if not turns or len(turns) < 2 or not turns[1][1]:
        print(f"{engine}: fail (session record has {len(turns or [])} turns with usage; cannot check the cache)")
        return 1
    fails = []
    for i in (0, 1):
        inp, read, write = turns[i][1][0]
        print(f"{engine}: turn {i + 1} input={inp} cacheRead={read} cacheWrite={write}")
    # Turn 1's whole prompt: Codex counts cached tokens inside input; the
    # others report uncached input, cache reads and cache writes apart.
    inp, read, write = turns[0][1][0]
    whole = (inp or 0) if engine == "codex" else (inp or 0) + (read or 0) + (write or 0)
    read1, read2 = read or 0, turns[1][1][0][1] or 0
    need = read1 + 0.9 * (whole - read1)
    if read2 < need:
        causes = turns[0][3] + turns[1][3]
        why = " (" + "; ".join(causes) + ")" if causes else ""
        fails.append(f"turn 2 read {read2} cached tokens, under {int(need)} (turn 1 read {read1} of {whole}; "
                     "turn 2 must also read 90% of the rest)" + why)
    if engine in ("pi", "claude"):
        clean = [t[0] for t in turns[:2]] == TURNS
    elif engine == "codex":
        clean = all(text in turns[0][4] for text in TURNS)
    else:
        clean = None
    print(f"{engine}: prompt is the person's text: {'n/a (frame in prompt by design)' if clean is None else 'yes' if clean else 'NO'}")
    if clean is False:
        fails.append("Heimdall text in the stored prompt")
    scheduled = "heimdall-job" in turns[1][2] or "to apply" in out or "Scheduled task" in out
    print(f"{engine}: turn 2 saw the scheduling rules: {'yes' if scheduled else 'NO'}")
    if not scheduled:
        fails.append("turn 2 proposed no job")
    print(f"{engine}: " + ("pass" if not fails else "FAIL: " + "; ".join(fails)))
    return 1 if fails else 0


if __name__ == "__main__":
    sys.exit(main())
