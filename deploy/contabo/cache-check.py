#!/usr/bin/env python3
"""Live prompt-cache gate for one engine (release check, not CI).

Owner, 2026-12-06: "cache miss is unacceptable". Runs two warm turns on one
engine, through `heimdall local` (scratch config and data in SCRATCH,
scheduler on, MEMENTO_PROCESSING=1) or, with --bare, on the engine's own
CLI without Heimdall (same turns, same native session mechanism, scratch
working directory, MEMENTO_PROCESSING=1), and checks from the engine's own
session record:

  - both turns' first model request reported usage (missing usage fails);
  - turn 2's first request read the cache. When turn 1's first request
    already read some (warm: the vendor's own prefix), turn 2 must read
    more than that plus at least 90% of the rest of that prompt. When turn
    1 read nothing (cold), its telemetry cannot tell a vendor prefix from
    conversation reuse, so turn 2 must read all of turn 1's prompt but
    max(512, 2%) tokens; at least 85% of it is INCONCLUSIVE, never a
    pass; less fails. Usage is per request; where only a turn's total is
    known (AGY: its ACP prompt result) and the turn made more than one
    request (it called a tool), the result is INCONCLUSIVE, never a pass;
  - the stored user prompts are exactly the person's two texts, in order,
    nothing added (pi, claude, codex; omp and agy carry Heimdall's frame
    in the prompt by design, and AGY keeps no readable record);
  - through Heimdall: no job (active or draft) after turn 1. A shared
    `heimdall local` chat stores turn 2's reminder as a draft; the check
    confirms it with a bare "yes" (answered by Heimdall, never sent to the
    engine, so the cache and prompt checks stay on turns 1 and 2) and then
    requires one active one-off job at tomorrow 09:00 UTC (as of turn 2)
    whose prompt or text names the activity.

Through Heimdall, the owner's policy (APPEND_SYSTEM.md) gate runs too
(engines but AGY; POLICY_CHECK=0 skips it). Heimdall gets policy_file = a
scratch copy of CACHE_CHECK_POLICY (the live file: a prompt hook that still
adds its own copy reads that file, so a second copy is caught) or of a
synthetic policy. The canonical text (trimmed) must be in the engine's
system-prompt channel exactly once, and nowhere else in the record: Pi's
system message sections['addendum'], the system blocks of every Claude
api-request-shape, Codex's developer items, OMP's one --append-system-prompt
(read from the running process). No prompt-hook header ("Hub
APPEND_SYSTEM.md") may appear in user or developer messages, so a hook copy
fails with a synthetic policy too. Then two relaunches of `heimdall local`
on the same data: turn 3 (same policy) must resume the same session, carry
the policy the same way and read from cache at least 90% of turn 2's last
request; the policy is edited, and turn 4 must carry the new text once and
the pre-edit text nowhere (Claude and Pi in the same session, Codex and OMP in a
fresh session, since resume can keep the original instructions).

    cache-check.py --policy-record ENGINE RECORD POLICY [AGENTS]

checks one native record already on disk (for example a live employee
Claude turn's transcript): POLICY's text once in the system channel, and,
with AGENTS, that file's text once, ahead of the policy.

Prints metrics only, never message content. Exit 0 pass, 1 fail,
2 setup, 3 inconclusive.

    cache-check.py HEIMDALL_BIN ENGINE SCRATCH_DIR [TIMEOUT_SECONDS]
    cache-check.py --bare ENGINE SCRATCH_DIR [TIMEOUT_SECONDS]

Native records are read where the engine keeps them (Pi and OMP through
Heimdall under ~/.local/state/heimdall, bare in SCRATCH; Claude under
CLAUDE_CONFIG_DIR or ~/.claude; Codex under CODEX_HOME or ~/.codex; more
roots, colon-separated, in CACHE_CHECK_ROOTS). AGY has no readable record:
its ACP (`agy acp`) output is copied by a shim in SCRATCH; bare, the check
drives `agy acp` itself (one process, two prompts, as a warm worker). The records the run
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
from datetime import datetime, timedelta, timezone
from glob import glob

TURNS = ["Say hello in one short sentence.", "Remind me tomorrow at 9:00 UTC to stretch."]
# Turn 2's reminder: the activity its job must name, the UTC wall time, and
# the reply that confirms a draft (Heimdall answers it; no engine turn).
ACTIVITY, AT_UTC, CONFIRM = "stretch", (9, 0), "yes"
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
    """AGY ACP (`agy acp`) JSON-RPC lines, as the shim copied them. A
    session/prompt result with usage ends a turn; its usage is that turn's
    total (agy 1.5.27: inputTokens uncached, cachedReadTokens,
    cachedWriteTokens), one request's only when the turn called no tool. A
    bare end_turn without usage is a steer handover, not a turn. The answer
    is the last text after the turn's last tool call."""
    turns, tools, text = [], 0, ""
    for e in events:
        if e.get("method") == "session/update":
            u = (e.get("params") or {}).get("update") or {}
            kind = u.get("sessionUpdate")
            if kind == "tool_call":
                tools, text = tools + 1, ""
            elif kind == "agent_message_chunk" and (u.get("content") or {}).get("type") == "text":
                text += u["content"].get("text") or ""
            continue
        r = e.get("result")
        if "method" in e or not isinstance(r, dict) or not r.get("stopReason") or "usage" not in r:
            continue
        u = r.get("usage") or {}
        t = turn()
        t["requests"].append(usage(u.get("inputTokens"), u.get("cachedReadTokens"), u.get("cachedWriteTokens")))
        t["aggregate"] = tools > 0
        t["answer"] = text
        turns.append(t)
        tools, text = 0, ""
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
        causes = turns[0]["causes"] + turns[1]["causes"]
        why = " (" + "; ".join(causes) + ")" if causes else ""
        miss = unsure if any(t["aggregate"] for t in turns[:2]) else fails
        if read1 == 0:
            # Cold turn 1: no vendor prefix is known, so a partial read may
            # be only the vendor's own prefix. Pass needs nearly all of it.
            # A small prompt makes the tight bar fall under the 85% floor
            # (or below zero): the floor and a nonzero read always hold.
            floor = (85 * whole + 99) // 100
            need = max(floor, whole - max(512, int(0.02 * whole)))
            lines.append(f"{name}: turn 2 read {read2} cached tokens; needs {need} (cold turn 1: whole prompt {whole})")
            if read2 <= 0 or read2 < floor:
                miss.append(f"turn 2 read {read2} cached tokens, under 85% of turn 1's {whole}" + why)
            elif read2 < need:
                unsure.append(f"turn 2 read {read2} of turn 1's {whole} cached tokens, under {need}: cold turn 1 cannot tell the vendor's prefix from conversation reuse" + why)
        else:
            need = read1 + 0.9 * (whole - read1)
            lines.append(f"{name}: turn 2 read {read2} cached tokens; needs over {read1} and {int(need)} (turn 1 read {read1} of {whole})")
            if read2 < need or read2 <= read1:
                miss.append(f"turn 2 read {read2} cached tokens, under {int(need)} or not over turn 1's {read1}" + why)
    checked = bare or engine in ("pi", "claude", "codex")
    if prompts is None or not checked:
        lines.append(f"{name}: stored prompts: n/a ({'no readable record' if prompts is None else 'frame in prompt by design'})")
    else:
        clean = prompts == TURNS
        lines.append(f"{name}: stored prompts are exactly the person's {len(TURNS)} texts: {'yes' if clean else 'NO'} ({len(prompts)} stored)")
        if not clean:
            fails.append("stored user prompts differ from the person's texts (" + str(len(prompts)) + " stored)")
    if not bare:
        ok, detail = reminder_check(jobs)
        lines.append(f"{name}: reminder job active at the requested time: {'yes' if ok else 'NO'} ({detail})")
        if not ok:
            fails.append(detail)
    status = FAIL if fails else INCONCLUSIVE if unsure else PASS
    detail = "; ".join(fails or unsure)
    lines.append(f"{name}: {status}" + (": " + detail if detail else ""))
    return status, lines


def reminder_check(jobs):
    """(ok, detail) from the scratch database's job rows: jobs is
    {"turn1": rows after turn 1, "final": rows after turn 2 and any
    confirmation, "due": "YYYY-MM-DDTHH:MM" UTC}; rows are (state, def JSON),
    None when unreadable."""
    if not jobs or jobs.get("turn1") is None or jobs.get("final") is None or not jobs.get("due"):
        return False, "job rows not read"
    early = [r for r in jobs["turn1"] if r[0] in ("active", "draft")]
    if early:
        return False, f"{len(early)} job(s) after turn 1"
    due = datetime.strptime(jobs["due"], "%Y-%m-%dT%H:%M").replace(tzinfo=timezone.utc)
    drafts = sum(1 for r in jobs["final"] if r[0] == "draft")
    match = []
    for state, raw in jobs["final"]:
        if state != "active":
            continue
        try:
            d = json.loads(raw)
            sched = d.get("schedule") or {}
            if sched.get("cron") or sched.get("every") or not sched.get("at"):
                continue
            from zoneinfo import ZoneInfo
            at = datetime.strptime(sched["at"][:16], "%Y-%m-%dT%H:%M").replace(tzinfo=ZoneInfo(d.get("tz") or "UTC"))
        except (ValueError, TypeError, KeyError, ImportError, LookupError):
            continue
        what = ((d.get("prompt") or "") + " " + (d.get("text") or "")).lower()
        if at.astimezone(timezone.utc) == due and ACTIVITY in what:
            match.append(d)
    if len(match) != 1:
        return False, f"no active reminder job at {jobs['due']} UTC naming the activity ({len(match)} match, {drafts} draft(s) left)"
    # The reminder must be the only job: an extra active one or a leftover
    # draft means the turn did more (or less) than set one reminder.
    active = sum(1 for r in jobs["final"] if r[0] == "active")
    if active != 1 or drafts:
        return False, f"want exactly one active job and no draft after turn 2 ({active} active, {drafts} draft(s))"
    return True, f"one active one-off job at {jobs['due']} UTC; none after turn 1"


# --- owner policy ----------------------------------------------------------

POLICY_RELAUNCH = ["Reply with one word: ready.", "Reply with one word: again."]

# The header the owner's prompt hook puts on its own policy copy. Counted in
# user/developer messages (outside the system channel; Codex: anywhere) so a
# hook copy fails even when the gate uses a synthetic policy whose text the
# hook does not carry.
HOOK_MARKER = "Hub APPEND_SYSTEM.md"


def canonical(path):
    with open(path, encoding="utf-8") as f:
        return f.read().strip()


def make_policy(work):
    """Writes the scratch policy file; returns its path."""
    src = os.environ.get("CACHE_CHECK_POLICY")
    if src:
        text = canonical(src)
    else:
        tag = uuid.uuid4().hex[:12]
        text = f"HEIMDALL-POLICY-START-{tag}\nSynthetic owner policy for the release gate.\nHEIMDALL-POLICY-END-{tag}"
    path = work + "/policy.md"
    with open(path, "w", encoding="utf-8") as f:
        f.write(text + "\n")
    return path


def edit_policy(path):
    """A new line ahead of the last one, as an owner edit would; a new mtime."""
    lines = canonical(path).splitlines()
    lines.insert(len(lines) - 1, "HEIMDALL-POLICY-UPDATE-" + uuid.uuid4().hex[:12])
    with open(path, "w", encoding="utf-8") as f:
        f.write("\n".join(lines) + "\n")
    later = time.time() + 2
    os.utime(path, (later, later))


def count_in(obj, text):
    """Occurrences of text in every string a decoded record entry holds."""
    if isinstance(obj, str):
        return obj.count(text)
    if isinstance(obj, dict):
        return sum(count_in(v, text) for v in obj.values())
    if isinstance(obj, list):
        return sum(count_in(v, text) for v in obj)
    return 0


def policy_counts(engine, events, text, rules=None, since=0):
    """(in channel, elsewhere, channel copies seen) for the policy text in a
    native record: the system-prompt channel of the newest launch, and every
    other place the record holds (user prompts, hook output). rules: the
    --append-system-prompt values of the running process (OMP, Pi). Claude:
    every api-request-shape from event index since on must carry the text
    exactly once (channel is 1 only then; else the first other count), and
    only events from since on count elsewhere."""
    channel, other, copies = 0, 0, 0
    if engine in ("pi", "omp"):
        system = None
        heads = []
        for e in events:
            if engine == "omp" and e.get("type") == "custom" and e.get("customType") == "committed-head":
                # OMP records the effective system prompt. Check every saved
                # version independently of the launch flag. Other fields
                # still count as outside the system channel.
                n = count_in((e.get("data") or {}).get("systemPrompt"), text)
                heads.append(n)
                other += count_in(e, text) - n
                continue
            m = e.get("message") or {}
            if e.get("type") == "message" and m.get("role") == "system":
                # The newest system message that carries the addendum (Pi
                # records later changes as patches of changed sections).
                if "addendum" in (m.get("sections") or {}):
                    system = m
            else:
                other += count_in(e, text)
        if engine == "pi" and system is not None:
            channel, copies = str((system.get("sections") or {}).get("addendum") or "").count(text), 1
        if rules is not None:
            rule_n = sum(r.count(text) for r in rules)
            if engine == "omp" or system is None or rule_n != 1:
                channel = rule_n
            copies = len(rules)
        if heads and text != HOOK_MARKER and channel == 1:
            channel = next((n for n in heads if n != 1), 1)
        if text == HOOK_MARKER:
            other += sum(heads)
    elif engine == "claude":
        shapes = claude_shapes(events, since)
        ev = events[since:]
        if shapes:
            counts = [shape_system(e).count(text) for e in shapes]
            channel, copies = next((c for c in counts if c != 1), 1), len(shapes)
        for e in ev:
            if e.get("type") != "api-request-shape":
                other += count_in(e, text)
        if rules is not None:
            copies = len(rules)
    elif engine == "codex":
        for e in events:
            p = e.get("payload") or {}
            if e.get("type") == "response_item" and p.get("type") == "message":
                n = text_of(p.get("content")).count(text)
                if p.get("role") == "developer":
                    channel += n
                    copies += 1 if n else 0
                else:
                    other += n
    return channel, other, copies


def shape_system(e):
    """The system text of one Claude api-request-shape entry."""
    return "".join(b.get("text", "") for b in (e.get("shape") or {}).get("system") or [] if isinstance(b, dict))


def claude_shapes(events, since=0):
    """Claude api-request-shape entries used from event index since on.
    Claude 2.1.337 logs api-request-shape once per unique shapeHash and
    references it by shapeHash on later api-request events (e.g. a cached
    relaunch resume with unchanged system prompt)."""
    by_hash = {e.get("shapeHash"): e for e in events if e.get("type") == "api-request-shape" and e.get("shapeHash")}
    out, seen_hashes = [], set()
    for e in events[since:]:
        t = e.get("type")
        if t == "api-request-shape":
            out.append(e)
            if e.get("shapeHash"):
                seen_hashes.add(e["shapeHash"])
        elif t == "api-request":
            h = e.get("shapeHash")
            if h and h in by_hash and h not in seen_hashes:
                out.append(by_hash[h])
                seen_hashes.add(h)
    return out


def stale_count(engine, events, old, current, rules=None, since=0):
    """Copies of earlier policy text outside copies of current policy text."""
    inside = current.count(old)
    if engine == "claude":
        ev = events[since:]
        shapes = claude_shapes(events, since)
        ch = sum(max(0, shape_system(e).count(old) - inside * shape_system(e).count(current)) for e in shapes)
        rest = [e for e in ev if e.get("type") != "api-request-shape"]
        other = max(0, sum(count_in(e, old) for e in rest) - inside * sum(count_in(e, current) for e in rest))
        return ch + other
    if engine in ("pi", "omp"):
        system, other_old, other_cur = None, 0, 0
        for e in events:
            m = e.get("message") or {}
            if e.get("type") == "message" and m.get("role") == "system":
                if "addendum" in (m.get("sections") or {}):
                    system = m
            else:
                other_old += count_in(e, old)
                other_cur += count_in(e, current)
        sys_n = 0
        if engine == "pi" and system is not None:
            add = str((system.get("sections") or {}).get("addendum") or "")
            sys_n = max(0, add.count(old) - inside * add.count(current))
        rule_n = sum(max(0, r.count(old) - inside * r.count(current)) for r in rules) if rules is not None else 0
        return max(sys_n, rule_n) + max(0, other_old - inside * other_cur)
    ch_old, other_old, _ = policy_counts(engine, events, old, rules, since)
    ch_cur, other_cur, _ = policy_counts(engine, events, current, rules, since)
    return max(0, ch_old - inside * ch_cur) + max(0, other_old - inside * other_cur)


def hook_marker_count(engine, events, current, since=0):
    """Copies of HOOK_MARKER outside the policy channel (plus extra Codex developer copies)."""
    ch, other, _ = policy_counts(engine, events, HOOK_MARKER, None, since)
    if engine == "codex":
        cur_ch, _, _ = policy_counts(engine, events, current, None, since)
        return other + max(0, ch - current.count(HOOK_MARKER) * cur_ch)
    return other


def policy_check(engine, label, events, text, rules=None, since=0, stale=()):
    """(fails, lines): the policy text once in the system channel and nowhere
    else; no stale text (an earlier policy, as a hook reading the live file
    or a resumed thread would carry it) anywhere; no prompt-hook header."""
    counts = policy_counts(engine, events, text, rules, since)
    fails, lines = policy_lines(engine, label, counts, len(rules) if rules is not None else None)
    for old in stale:
        n = stale_count(engine, events, old, text, rules, since)
        lines.append(f"{engine}: policy {label}: earlier policy text {n}")
        if n > 0:
            fails.append(f"policy {label}: {n} copies of the earlier policy text (stale thread or hook)")
    n = hook_marker_count(engine, events, text, since)
    lines.append(f"{engine}: policy {label}: prompt-hook headers {n}")
    if n:
        fails.append(f"policy {label}: {n} prompt-hook headers ({HOOK_MARKER!r})")
    return fails, lines


def policy_lines(name, label, counts, flags=None):
    """(fails, lines) for one policy check: exactly once in the channel and
    nowhere else; flags: --append-system-prompt flags on the running process."""
    channel, other, _ = counts
    fails = []
    line = f"{name}: policy {label}: in system channel {channel}, elsewhere {other}"
    if flags is not None:
        line += f", --append-system-prompt flags {flags}"
        if flags != 1:
            fails.append(f"policy {label}: {flags} --append-system-prompt flags")
    if channel != 1:
        fails.append(f"policy {label}: {channel} copies in the system channel, want 1")
    if other:
        fails.append(f"policy {label}: {other} copies outside the system channel (a prompt hook or the prompt)")
    return fails, [line]


def live_rules(engine, sid):
    """--append-system-prompt values of the running Pi/OMP process of the
    session; None when none is found."""
    found = None
    for d in glob("/proc/[0-9]*"):
        try:
            with open(d + "/cmdline", "rb") as f:
                argv = [a.decode("utf-8", "replace") for a in f.read().split(b"\0") if a]
        except OSError:
            continue
        if not any(argv[i] == "--session-dir" and argv[i + 1].endswith(f"/{engine}/{sid}") for i in range(len(argv) - 1)):
            continue
        found = [argv[i + 1] for i in range(len(argv) - 1) if argv[i] == "--append-system-prompt"]
    return found


def bound_session(work, engine):
    try:
        c = sqlite3.connect(f"file:{work}/data/heimdall.db?mode=ro", uri=True)
        try:
            row = c.execute("SELECT native_id FROM sessions WHERE harness=?", (engine,)).fetchone()
            return row[0] if row else None
        finally:
            c.close()
    except sqlite3.Error:
        return None


def events_of(engine, sid, work):
    if engine in ("pi", "omp"):
        d = f"{HOME}/.local/state/heimdall/sessions/{engine}/{sid}"
        return [e for f in sorted(glob(d + "/*.jsonl")) for e in jsonl(f)], d
    path = find(sid + ".jsonl", roots("CLAUDE_CONFIG_DIR" if engine == "claude" else "CODEX_HOME", HOME + ("/.claude" if engine == "claude" else "/.codex")))
    return (jsonl(path) if path else []), path


def relaunch_check(engine, turns):
    """(fails, lines): turn 3, after a relaunch with the same policy, read
    from cache at least 90% of the retained prefix. For Pi, native-context.ts
    holds turn 2's ephemeral context in RAM only, so a cold process restart
    reuses turn 1's whole prompt (system + tools + skills + policy + turn 1)."""
    if len(turns) < 3 or not turns[1]["requests"] or not turns[2]["requests"] or turns[1]["requests"][-1] is None or turns[2]["requests"][0] is None:
        return ["relaunch: turn 3 or its usage missing"], []
    if engine == "pi" and turns[0]["requests"] and turns[0]["requests"][0] is not None:
        inp, read, write = turns[0]["requests"][0]
        label = "turn 1's whole prompt"
    else:
        inp, read, write = turns[1]["requests"][-1]
        label = "turn 2's last request"
    whole = inp if engine == "codex" else inp + read + (write or 0)
    got = turns[2]["requests"][0][1]
    need = int(0.9 * whole)
    line = f"relaunch: turn 3 read {got} cached tokens; needs {need} ({label} {whole})"
    return ([] if got >= need else [f"relaunch resume read {got} cached tokens, under {need}"]), [line]


def policy_record(engine, path, policy, agents=None):
    """--policy-record: one native record on disk."""
    events = jsonl(path)
    text = canonical(policy)
    fails, lines = policy_check(engine, "in the record", events, text)
    if agents:
        a = canonical(agents)
        ch, other, _ = policy_counts(engine, events, a)
        lines.append(f"{engine}: AGENTS.md: in system channel {ch}, elsewhere {other}")
        if ch != 1 or other:
            fails.append(f"AGENTS.md {ch} copies in the system channel and {other} elsewhere, want 1 and 0")
        if engine == "claude":
            for e in events:
                if e.get("type") != "api-request-shape":
                    continue
                system = shape_system(e)
                if a in system and text in system and system.index(a) > system.index(text):
                    fails.append("AGENTS.md comes after the policy")
                    break
    status = FAIL if fails else PASS
    lines.append(f"{engine}: policy record: {status}" + (": " + "; ".join(fails) if fails else ""))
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


def job_rows(work):
    """(state, def) of every job in the scratch database; None if unreadable."""
    try:
        c = sqlite3.connect(f"file:{work}/data/heimdall.db?mode=ro", uri=True)
        try:
            return c.execute("SELECT state, def FROM jobs").fetchall()
        finally:
            c.close()
    except sqlite3.Error:
        return None


def drive_heimdall(binary, engine, work, limit, policy=None):
    owner = {"user": os.environ.get("USER") or os.getlogin(), "dir": work}
    if engine == "agy":
        owner["path"] = agy_shim(work) + os.pathsep + os.environ.get("PATH", "")
    cfg = {
        "data_dir": work + "/data", "mode": "corporate", "standalone_access": True,
        "owners": ["local:owner"], "harness_order": [engine], "max_parallel": 2,
        "run_as": {"owner": owner, "employee": {"user": "nobody"}},
        "scheduler": {"enabled": True, "default_tz": "UTC", "max_concurrent": 1},
    }
    if policy:
        cfg["policy_file"] = policy
    with open(work + "/config.json", "w") as f:
        json.dump(cfg, f)
    with open(work + "/err", "w") as err:
        p = subprocess.Popen([binary, "local", "-config", work + "/config.json", "-as", "owner"],
                             stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=err, text=True, env=clean_env())
    lines, jobs = [], {"turn1": None, "final": None, "due": None}

    def read():
        for line in p.stdout:
            lines.append((time.time(), line))

    def send(text):
        """Send one line; True once a reply block came, then 8 s of quiet
        (a job card follows the answer)."""
        n, start = len(lines), time.time()
        p.stdin.write(text + "\n")
        p.stdin.flush()
        while time.time() - start < limit:
            time.sleep(0.5)
            new = lines[n:]
            if any(l.startswith("── ") for _, l in new) and time.time() - new[-1][0] > 8:
                return True
        return False

    threading.Thread(target=read, daemon=True).start()
    replied = 0
    for i, text in enumerate(TURNS):
        if i == 1:
            tomorrow = datetime.now(timezone.utc) + timedelta(days=1)
            jobs["due"] = tomorrow.replace(hour=AT_UTC[0], minute=AT_UTC[1]).strftime("%Y-%m-%dT%H:%M")
        if not send(text):
            break
        replied += 1
        if i == 0:
            jobs["turn1"] = job_rows(work)
    if replied == len(TURNS):
        rows = job_rows(work)
        # The local chat is not private: an owner's job waits as a draft.
        # A bare yes confirms it; Heimdall answers, no engine turn runs.
        if rows and any(r[0] == "draft" for r in rows) and send(CONFIRM):
            rows = job_rows(work)
        jobs["final"] = rows
    rules = live_rules(engine, bound_session(work, engine)) if policy and engine in ("pi", "omp") else None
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
    return replied, sid, jobs, rules


def relaunch(binary, engine, work, limit, text):
    """One more `heimdall local` on the same config and data: one turn.
    (replied, bound session, --append-system-prompt values of Pi/OMP)."""
    with open(work + "/err", "a") as err:
        p = subprocess.Popen([binary, "local", "-config", work + "/config.json", "-as", "owner"],
                             stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=err, text=True, env=clean_env())
    lines = []
    threading.Thread(target=lambda: [lines.append((time.time(), l)) for l in p.stdout], daemon=True).start()
    p.stdin.write(text + "\n")
    p.stdin.flush()
    replied, start = False, time.time()
    while time.time() - start < limit:
        time.sleep(0.5)
        if any(l.startswith("── ") for _, l in lines) and time.time() - lines[-1][0] > 4:
            replied = True
            break
    rules = live_rules(engine, bound_session(work, engine)) if engine in ("pi", "omp") else None
    p.stdin.close()
    try:
        p.wait(120)
    except subprocess.TimeoutExpired:
        p.kill()
    return replied, bound_session(work, engine), rules


def policy_gate(binary, engine, work, limit, policy, sid, rules):
    """(status, lines) of the owner's policy gate after the two cache turns."""
    name, fails, lines = engine, [], []
    text = canonical(policy)
    events, created = events_of(engine, sid, work)
    f, l = policy_check(name, "turns 1-2", events, text, rules)
    fails, lines = fails + f, lines + l
    seen = len(events)
    ok, sid3, rules3 = relaunch(binary, engine, work, limit, POLICY_RELAUNCH[0])
    if not ok or sid3 != sid:
        fails.append(f"relaunch: turn 3 {'got no reply' if not ok else 'did not resume the session'}")
    else:
        events = events_of(engine, sid, work)[0]
        parse = {"pi": parse_pi, "omp": parse_pi, "claude": parse_claude, "codex": parse_codex}[engine]
        f, l = relaunch_check(engine, parse(events)[0])
        fails, lines = fails + f, lines + [name + ": " + x for x in l]
        f, l = policy_check(name, "turn 3", events, text, rules3, since=seen)
        fails, lines = fails + f, lines + l
        seen = len(events)
    before = text
    edit_policy(policy)
    text = canonical(policy)
    ok, sid4, rules4 = relaunch(binary, engine, work, limit, POLICY_RELAUNCH[1])
    want_new = engine in ("codex", "omp")
    if not ok or not sid4 or (sid4 != sid) != want_new:
        fails.append(f"policy edit: turn 4 {'got no reply' if not ok else ('kept the stale Codex thread' if want_new else 'did not resume the session')}")
    else:
        ev4, path4 = events_of(engine, sid4, work)
        if path4 and path4 != created:
            with open(work + "/created.txt", "a") as fh:
                fh.write(path4 + "\n")
        # Turn 4 alone (a fresh session is a new record), with the
        # pre-edit text as stale: a resumed old thread or a hook copy of the
        # unedited live file fails.
        f, l = policy_check(name, "after the edit", ev4, text, rules4, since=seen if sid4 == sid else 0, stale=(before,))
        fails, lines = fails + f, lines + l
    status = FAIL if fails else PASS
    lines.append(f"{name}: policy gate: {status}" + (": " + "; ".join(fails) if fails else ""))
    return status, lines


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
                return drive_bare_agy(work, limit)
            else:
                raise SystemExit(2)
        except subprocess.TimeoutExpired:
            break
        if r.returncode != 0:
            break
        replied += 1
    return replied, sid, None


def drive_bare_agy(work, limit):
    """Two prompts on one `agy acp` process (a warm worker's path), owner
    flags as Heimdall launches them. A permission request is rejected once
    and any other request refused, as Heimdall does; that turn then fails."""
    import queue
    cwd = work + "/cwd"
    with open(work + "/err", "a") as err:
        p = subprocess.Popen(["agy", "acp", "--dangerously-skip-permissions"], stdin=subprocess.PIPE, stdout=subprocess.PIPE,
                             stderr=err, text=True, env=clean_env(), cwd=cwd)
    q, log = queue.Queue(), open(work + "/agy-events.jsonl", "a")

    def read():
        for line in p.stdout:
            log.write(line)
            log.flush()
            try:
                q.put(json.loads(line))
            except ValueError:
                pass
        q.put(None)

    threading.Thread(target=read, daemon=True).start()
    ids = iter(range(1, 100))

    def call(method, params):
        rid = next(ids)
        p.stdin.write(json.dumps({"jsonrpc": "2.0", "id": rid, "method": method, "params": params}) + "\n")
        p.stdin.flush()
        end, asked = time.time() + limit, False
        while time.time() < end:
            try:
                m = q.get(timeout=max(0.1, end - time.time()))
            except queue.Empty:
                break
            if m is None:
                return None
            if "method" in m and "id" in m:
                asked = True
                reply = {"jsonrpc": "2.0", "id": m["id"]}
                opts = (m.get("params") or {}).get("options") or []
                pick = next((o.get("optionId") for o in opts if o.get("kind") == "reject_once"), None)
                if m["method"] == "session/request_permission":
                    reply["result"] = {"outcome": {"outcome": "selected", "optionId": pick} if pick else {"outcome": "cancelled"}}
                else:
                    reply["error"] = {"code": -32601, "message": "not answered"}
                p.stdin.write(json.dumps(reply) + "\n")
                p.stdin.flush()
            elif m.get("id") == rid and "method" not in m:
                return None if asked or "error" in m else m.get("result")
        return None

    sid, replied = None, 0
    try:
        init = {"protocolVersion": 1, "clientCapabilities": {"fs": {"readTextFile": False, "writeTextFile": False}, "terminal": False},
                "clientInfo": {"name": "cache-check", "version": "1"}}
        if call("initialize", init) is not None:
            r = call("session/new", {"cwd": cwd, "mcpServers": []})
            sid = (r or {}).get("sessionId")
            for text in TURNS if sid else []:
                if call("session/prompt", {"sessionId": sid, "prompt": [{"type": "text", "text": text}]}) is None:
                    break
                replied += 1
    finally:
        try:
            p.stdin.close()
            p.wait(timeout=30)
        except (OSError, subprocess.TimeoutExpired):
            p.kill()
        log.close()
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
    if len(argv) > 1 and argv[1] == "--policy-record":
        if len(argv) < 5:
            print(__doc__.strip().splitlines()[0], file=sys.stderr)
            return 2
        status, lines = policy_record(argv[2], argv[3], argv[4], argv[5] if len(argv) > 5 else None)
        print("\n".join(lines))
        return EXIT[status]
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
    gate = not bare and engine != "agy" and os.environ.get("POLICY_CHECK", "1") != "0"
    policy = make_policy(work) if gate else None
    if bare:
        replied, sid, jobs = drive_bare(engine, work, limit)
        rules = None
    else:
        replied, sid, jobs, rules = drive_heimdall(binary, engine, work, limit, policy)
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
    if gate:
        pstatus, plines = policy_gate(binary, engine, work, limit, policy, sid, rules)
        lines += plines
        if pstatus == FAIL:
            status = FAIL
    print("\n".join(lines))
    return EXIT[status]


if __name__ == "__main__":
    sys.exit(main(sys.argv))
