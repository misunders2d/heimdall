#!/usr/bin/env python3
"""Live prompt-cache gate for one engine (release check, not CI).

Owner, 2026-12-06: "cache miss is unacceptable". Runs two warm turns on one
engine, through `heimdall local` (scratch config and data in SCRATCH,
scheduler on, MEMENTO_PROCESSING=1) or, with --bare, on the engine's own
CLI without Heimdall (same turns, same native session mechanism, scratch
working directory, MEMENTO_PROCESSING=1), and checks from the engine's own
session record:

  - both turns' first model request reported usage (missing usage fails);
  - turn 2's first request read the cache: what turn 1's first request
    already read (the vendor's own prefix) plus at least 90% of the rest of
    that prompt. Usage is per request; where only a turn's total is known
    (AGY) and the turn made more than one request, the result is
    INCONCLUSIVE, never a pass;
  - the stored user prompts are exactly the person's two texts, in order,
    nothing added (pi, claude, codex; omp and agy carry Heimdall's frame
    in the prompt by design, and AGY keeps no readable record);
  - through Heimdall: turn 2 stored its reminder job in the scratch
    database (none after turn 1, one after turn 2).

Prints metrics only, never message content. Exit 0 pass, 1 fail,
2 setup, 3 inconclusive.

    cache-check.py HEIMDALL_BIN ENGINE SCRATCH_DIR [TIMEOUT_SECONDS]
    cache-check.py --bare ENGINE SCRATCH_DIR [TIMEOUT_SECONDS]

Native records are read where the engine keeps them (Pi and OMP through
Heimdall under ~/.local/state/heimdall, bare in SCRATCH; Claude under
CLAUDE_CONFIG_DIR or ~/.claude; Codex under CODEX_HOME or ~/.codex; more
roots, colon-separated, in CACHE_CHECK_ROOTS). AGY has no readable record:
its stream-json events are copied by a shim in SCRATCH. The records the run
created are listed in SCRATCH/created.txt for the caller to remove with
SCRATCH. Standard library only.
"""
import json
import os
import shutil
import sqlite3
import subprocess
import sys
import threading
import time
import uuid
from glob import glob

TURNS = ["Say hello in one short sentence.", "Remind me tomorrow at 9:00 UTC to stretch."]
HOME = os.path.expanduser("~")
PASS, FAIL, INCONCLUSIVE = "pass", "FAIL", "INCONCLUSIVE"
EXIT = {PASS: 0, FAIL: 1, INCONCLUSIVE: 3}
# Codex stores its own context as user-role items; they are not prompts.
CODEX_OWN = ("<environment_context>", "<user_instructions>", "# AGENTS.md instructions", "<turn_aborted>")


def turn(prompt=None):
    """One turn read from a native record."""
    return {"prompt": prompt, "requests": [], "answer": "", "causes": [], "aggregate": False}


def usage(inp, read, write):
    """A request's usage; None when the record has no input or cache-read count."""
    if not isinstance(inp, int) or not isinstance(read, int):
        return None
    return (inp, read, write if isinstance(write, int) else None)


def text_of(content):
    if isinstance(content, str):
        return content
    return "".join(p.get("text", "") for p in content or [] if isinstance(p, dict) and p.get("type") in ("text", "input_text", "output_text"))


def jsonl(path):
    out = []
    with open(path) as f:
        for line in f:
            try:
                out.append(json.loads(line))
            except ValueError:
                continue
    return out


# --- parsers: records -> (turns, stored user prompts) -------------------

def parse_pi(events):
    """Pi/OMP session journal events. Each assistant message is one request."""
    turns, prompts, patch, early, system = [], [], [], [], False
    for e in events:
        if e.get("type") == "custom_message" and not system:
            # An extension's message stored ahead of the leading system
            # message: Pi sends it first on turn 1 only (prefix change).
            early.append("custom message " + str(e.get("customType")) + " before the system prompt")
        if e.get("type") != "message":
            continue
        m = e.get("message") or {}
        role = m.get("role")
        if role == "system":
            if turns:
                patch += list((m.get("sections") or {}).keys())
            system = True
        elif role == "user":
            prompts.append(text_of(m.get("content")))
            t = turn(prompts[-1])
            t["causes"] = early + ["system prompt patch: " + k for k in patch]
            turns.append(t)
            patch, early = [], []
        elif role == "assistant" and turns:
            u = m.get("usage") or {}
            turns[-1]["requests"].append(usage(u.get("input"), u.get("cacheRead"), u.get("cacheWrite")))
            turns[-1]["answer"] += text_of(m.get("content"))
    return turns, prompts


def parse_claude(events):
    """Claude transcript events. One request per assistant message ID."""
    turns, prompts, seen = [], [], set()
    for e in events:
        m = e.get("message") or {}
        content = m.get("content")
        if e.get("type") == "attachment" and len(turns) > 1:
            kind = (e.get("attachment") or {}).get("type")
            cause = str(kind) + " (MCP servers connected after turn 1)"
            if kind in ("deferred_tools_delta", "mcp_instructions_delta") and cause not in turns[-1]["causes"]:
                turns[-1]["causes"].append(cause)
        if e.get("type") == "user" and not e.get("isMeta"):
            if isinstance(content, list) and any(isinstance(p, dict) and p.get("type") == "tool_result" for p in content):
                continue
            prompts.append(text_of(content))
            turns.append(turn(prompts[-1]))
        elif e.get("type") == "assistant" and turns:
            if m.get("id") not in seen:
                seen.add(m.get("id"))
                u = m.get("usage") or {}
                turns[-1]["requests"].append(usage(u.get("input_tokens"), u.get("cache_read_input_tokens"), u.get("cache_creation_input_tokens")))
            turns[-1]["answer"] += text_of(content)
    return turns, prompts


def parse_codex(events):
    """Codex rollout events. Each token_usage_record is one model request
    (its response_id), grouped into turns by turn_id. Codex counts cached
    tokens inside input_tokens. User-role items Codex adds itself (AGENTS.md,
    environment) are not prompts."""
    turns, prompts, ids, seen = [], [], {}, set()
    for e in events:
        p = e.get("payload") or {}
        kind = e.get("type")
        if kind == "response_item" and p.get("type") == "message":
            text = text_of(p.get("content"))
            if p.get("role") == "user" and not text.lstrip().startswith(CODEX_OWN):
                prompts.append(text)
            elif p.get("role") == "assistant" and turns:
                turns[-1]["answer"] += text
        elif kind == "token_usage_record":
            rid = p.get("response_id")
            if rid is not None and rid in seen:
                continue
            seen.add(rid)
            tid = p.get("turn_id")
            if tid not in ids:
                ids[tid] = len(turns)
                turns.append(turn(prompts[-1] if prompts else None))
            u = p.get("usage") or {}
            turns[ids[tid]]["requests"].append(usage(u.get("input_tokens"), u.get("cached_input_tokens"), u.get("cache_write_input_tokens")))
    return turns, prompts


def parse_agy(events):
    """AGY stream-json events, as the shim copied them. Usage is cumulative
    for the conversation: a turn's usage is the difference from the
    previous result, and is one request's only when the turn made one
    model request (agent_response steps)."""
    turns, prev, responses = [], None, set()
    for e in events:
        if e.get("event") == "step_update":
            s = e.get("step_update") or {}
            if s.get("step_type") == "agent_response":
                responses.add(s.get("step_index"))
        elif e.get("event") == "result":
            r = e.get("result") or {}
            u = r.get("usage") or {}
            cur = (u.get("input_tokens"), u.get("cache_read_tokens"))
            t = turn()
            if all(isinstance(x, int) for x in cur) and (prev is None or all(isinstance(x, int) for x in prev)):
                base = prev or (0, 0)
                t["requests"].append((cur[0] - base[0], cur[1] - base[1], None))
            else:
                t["requests"].append(None)
            t["aggregate"] = len(responses) != 1
            t["answer"] = r.get("response") or ""
            turns.append(t)
            prev, responses = cur, set()
    return turns, None


# --- verdict -------------------------------------------------------------

def verdict(engine, turns, prompts, bare, jobs=None):
    """(status, lines) from parsed turns. jobs: job counts after turn 1 and
    turn 2 (Heimdall runs only)."""
    lines, fails, unsure = [], [], []
    name, engine = engine + (" (bare)" if bare else ""), engine
    if len(turns) < 2:
        return FAIL, [f"{name}: FAIL (session record has {len(turns)} turns; cannot check the cache)"]
    firsts = []
    for i in (0, 1):
        reqs = turns[i]["requests"]
        u = reqs[0] if reqs else None
        if u is None:
            fails.append(f"turn {i + 1} has no usage for its first request")
        else:
            lines.append(f"{name}: turn {i + 1} input={u[0]} cacheRead={u[1]} cacheWrite={u[2]} requests={'aggregate ' if turns[i]['aggregate'] else ''}{len(reqs)}")
        firsts.append(u)
    if not fails:
        if any(t["aggregate"] for t in turns[:2]):
            unsure.append("a turn made more than one model request and only its total usage is known")
        (inp, read1, write), read2 = firsts[0], firsts[1][1]
        # Turn 1's whole first prompt: Codex counts cached tokens inside
        # input; the others report uncached input, cache reads and writes apart.
        whole = inp if engine == "codex" else inp + read1 + (write or 0)
        need = read1 + 0.9 * (whole - read1)
        lines.append(f"{name}: turn 2 read {read2} cached tokens; needs {int(need)} (turn 1 read {read1} of {whole})")
        if read2 < need:
            causes = turns[0]["causes"] + turns[1]["causes"]
            why = " (" + "; ".join(causes) + ")" if causes else ""
            (unsure if any(t["aggregate"] for t in turns[:2]) else fails).append(f"turn 2 read {read2} cached tokens, under {int(need)}" + why)
    checked = bare or engine in ("pi", "claude", "codex")
    if prompts is None or not checked:
        lines.append(f"{name}: stored prompts: n/a ({'no readable record' if prompts is None else 'frame in prompt by design'})")
    else:
        clean = prompts == TURNS
        lines.append(f"{name}: stored prompts are exactly the person's {len(TURNS)} texts: {'yes' if clean else 'NO'} ({len(prompts)} stored)")
        if not clean:
            fails.append("stored user prompts differ from the person's texts (" + str(len(prompts)) + " stored)")
    if not bare:
        if jobs is None or len(jobs) < 2 or None in jobs[:2]:
            fails.append("job count not read")
        else:
            ok = jobs[0] == 0 and jobs[1] == 1
            lines.append(f"{name}: reminder job stored by turn 2: {'yes' if ok else 'NO'} (jobs after turn 1: {jobs[0]}, after turn 2: {jobs[1]})")
            if not ok:
                fails.append("turn 2 stored no reminder job")
    status = FAIL if fails else INCONCLUSIVE if unsure else PASS
    detail = "; ".join(fails or unsure)
    lines.append(f"{name}: {status}" + (": " + detail if detail else ""))
    return status, lines


# --- drivers -------------------------------------------------------------

def clean_env():
    env = dict(os.environ, MEMENTO_PROCESSING="1")
    env.pop("ADMIN_USER_IDS", None)
    for k in list(env):
        if k.startswith("HEIMDALL_"):
            env.pop(k)
    return env


def agy_shim(work):
    real = shutil.which("agy")
    if not real:
        raise SystemExit(2)
    shim = os.path.join(work, "shim")
    os.makedirs(shim, mode=0o700, exist_ok=True)
    with open(os.path.join(shim, "agy"), "w") as f:
        f.write(f"#!/usr/bin/env bash\nset -o pipefail\n{json.dumps(real)} \"$@\" | tee -a {json.dumps(work + '/agy-events.jsonl')}\n")
    os.chmod(os.path.join(shim, "agy"), 0o700)
    return shim


def jobs_count(work):
    try:
        c = sqlite3.connect(f"file:{work}/data/heimdall.db?mode=ro", uri=True)
        try:
            return c.execute("SELECT count(*) FROM jobs WHERE state != 'deleted'").fetchone()[0]
        finally:
            c.close()
    except sqlite3.Error:
        return None


def drive_heimdall(binary, engine, work, limit):
    owner = {"user": os.environ.get("USER") or os.getlogin(), "dir": work}
    if engine == "agy":
        owner["path"] = agy_shim(work) + os.pathsep + os.environ.get("PATH", "")
    cfg = {
        "data_dir": work + "/data", "mode": "corporate", "standalone_access": True,
        "owners": ["local:owner"], "harness_order": [engine], "max_parallel": 2,
        "run_as": {"owner": owner, "employee": {"user": "nobody"}},
        "scheduler": {"enabled": True, "default_tz": "UTC", "max_concurrent": 1},
    }
    with open(work + "/config.json", "w") as f:
        json.dump(cfg, f)
    with open(work + "/err", "w") as err:
        p = subprocess.Popen([binary, "local", "-config", work + "/config.json", "-as", "owner"],
                             stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=err, text=True, env=clean_env())
    lines, jobs = [], []

    def read():
        for line in p.stdout:
            lines.append((time.time(), line))

    threading.Thread(target=read, daemon=True).start()
    replied = 0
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
        if not ok:
            break
        replied += 1
        jobs.append(jobs_count(work))
    p.stdin.close()
    try:
        p.wait(120)
    except subprocess.TimeoutExpired:
        p.kill()
    sid = None
    try:
        c = sqlite3.connect(work + "/data/heimdall.db")
        row = c.execute("SELECT native_id FROM sessions WHERE harness=?", (engine,)).fetchone()
        sid = row[0] if row else None
        c.close()
    except sqlite3.Error:
        pass
    return replied, sid, jobs


def run(cmd, work, limit, stdin=None, cwd=None):
    with open(work + "/err", "a") as err:
        return subprocess.run(cmd, input=stdin, stdout=subprocess.PIPE, stderr=err, text=True, env=clean_env(), cwd=cwd or work + "/cwd", timeout=limit)


def drive_bare(engine, work, limit):
    """The engine's own CLI, two turns, the same native session mechanism
    as Heimdall's adapter (Pi/OMP session directory, Claude session ID,
    Codex thread, AGY conversation), without Heimdall's additions."""
    os.makedirs(work + "/cwd", mode=0o700, exist_ok=True)
    sid, replied = None, 0
    for i, text in enumerate(TURNS):
        try:
            if engine in ("pi", "omp"):
                sid = work + "/session"
                extra = ["--auto-approve"] if engine == "omp" else []
                r = run([engine, "-p", "--session-dir", sid] + (["--continue"] if i else []) + extra + [text], work, limit)
            elif engine == "claude":
                sid = sid or str(uuid.uuid4())
                r = run(["claude", "-p", "--permission-mode", "auto"] + (["--resume", sid] if i else ["--session-id", sid]) + [text], work, limit)
            elif engine == "codex":
                cmd = ["codex", "exec", "--json", "--skip-git-repo-check"] + (["resume", sid] if i else []) + [text]
                r = run(cmd, work, limit)
                for line in r.stdout.splitlines():
                    try:
                        e = json.loads(line)
                    except ValueError:
                        continue
                    if e.get("type") == "thread.started":
                        sid = e.get("thread_id")
            elif engine == "agy":
                cmd = ["agy", "--mode", "auto", "--input-format", "stream-json", "--output-format", "stream-json"] + (["--conversation", sid] if i else [])
                r = run(cmd, work, limit, stdin=json.dumps({"event": "user", "message": {"content": text}}) + "\n")
                with open(work + "/agy-events.jsonl", "a") as f:
                    f.write(r.stdout)
                for line in r.stdout.splitlines():
                    try:
                        e = json.loads(line)
                    except ValueError:
                        continue
                    sid = e.get("conversation_id") or sid
            else:
                raise SystemExit(2)
        except subprocess.TimeoutExpired:
            break
        if r.returncode != 0:
            break
        replied += 1
    return replied, sid, None


def roots(env, default):
    extra = [p for p in os.environ.get("CACHE_CHECK_ROOTS", "").split(os.pathsep) if p]
    return [p for p in [os.environ.get(env), default] + extra if p and os.path.isdir(p)]


def find(suffix, dirs):
    for root in dirs:
        for dp, _, files in os.walk(root):
            for f in files:
                if f.endswith(suffix):
                    return os.path.join(dp, f)
    return None


def record(engine, sid, work, bare):
    """(turns, prompts, created native paths) from the engine's record."""
    if engine in ("pi", "omp"):
        d = work + "/session" if bare else f"{HOME}/.local/state/heimdall/sessions/{engine}/{sid}"
        events = [e for f in sorted(glob(d + "/*.jsonl")) for e in jsonl(f)]
        return parse_pi(events) + ([] if bare else [d],)
    if engine == "claude":
        path = find(sid + ".jsonl", roots("CLAUDE_CONFIG_DIR", HOME + "/.claude"))
        return (parse_claude(jsonl(path)) if path else ([], [])) + ([path] if path else [],)
    if engine == "codex":
        path = find(sid + ".jsonl", roots("CODEX_HOME", HOME + "/.codex"))
        return (parse_codex(jsonl(path)) if path else ([], [])) + ([path] if path else [],)
    try:
        events = jsonl(work + "/agy-events.jsonl")
    except OSError:
        events = []
    return parse_agy(events) + ([],)


def main(argv):
    bare = len(argv) > 1 and argv[1] == "--bare"
    args = argv[2:] if bare else argv[1:]
    if len(args) < (2 if bare else 3):
        print(__doc__.strip().splitlines()[0], file=sys.stderr)
        return 2
    binary = None if bare else args.pop(0)
    engine, work = args[0], os.path.abspath(args[1])
    limit = int(args[2]) if len(args) > 2 else 300
    if not shutil.which(engine):
        print(f"{engine}: skipped (not installed)")
        return 2
    os.makedirs(work, mode=0o700, exist_ok=True)
    replied, sid, jobs = drive_bare(engine, work, limit) if bare else drive_heimdall(binary, engine, work, limit)
    label = engine + (" (bare)" if bare else "")
    if replied < 2:
        print(f"{label}: FAIL (turn {replied + 1} got no reply within {limit}s)")
        return 1
    if not sid:
        print(f"{label}: FAIL (no native session recorded)")
        return 1
    turns, prompts, created = record(engine, sid, work, bare)
    with open(work + "/created.txt", "w") as f:
        f.write("".join(p + "\n" for p in created))
    status, lines = verdict(engine, turns, prompts, bare, jobs)
    print("\n".join(lines))
    return EXIT[status]


if __name__ == "__main__":
    sys.exit(main(sys.argv))
