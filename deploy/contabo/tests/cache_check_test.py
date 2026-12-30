#!/usr/bin/env python3
"""Unit tests for deploy/contabo/cache-check.py (parsers and verdict only;
no engine runs).
python3 -m unittest discover -s deploy/contabo -p '*_test.py'"""
import importlib.util
import sys

sys.dont_write_bytecode = True
import os
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
spec = importlib.util.spec_from_file_location("cache_check", os.path.join(HERE, "..", "cache-check.py"))
cc = importlib.util.module_from_spec(spec)
spec.loader.exec_module(cc)
T1, T2 = cc.TURNS


def pi_events(usage1, usage2, prompts=(T1, T2), answer2="Done, I set the reminder."):
    ev = [{"type": "message", "message": {"role": "system", "content": "S"}}]
    answers = ["Hello!", answer2]
    for i, p in enumerate(prompts):
        ev.append({"type": "message", "message": {"role": "user", "content": p}})
        u = (usage1, usage2)[min(i, 1)]
        ev.append({"type": "message", "message": {"role": "assistant", "content": [{"type": "text", "text": answers[min(i, 1)]}], "usage": u}})
    return ev


GOOD1 = {"input": 300, "cacheRead": 9000, "cacheWrite": 700}
GOOD2 = {"input": 120, "cacheRead": 9950, "cacheWrite": 200}

DUE = "2026-12-08T09:00"


def reminder(state="active", at="2026-12-08T09:00", tz="UTC", prompt="Remind the person to stretch.", kind="agent", text=None):
    # The def as Heimdall stores it (printed from a stored one-off job):
    # {"name","kind","schedule":{"at"},"tz","to","prompt"|"text","overlap","session"}.
    d = {"name": "stretch", "kind": kind, "schedule": {"at": at}, "tz": tz, "to": "here"}
    if text is not None:
        d["text"] = text
    else:
        d["prompt"] = prompt
    d.update({"overlap": "skip", "session": "fresh"})
    return (state, __import__("json").dumps(d))


# Job rows as the scratch database holds them: none after turn 1, the
# confirmed reminder at the end.
JOBS_OK = {"turn1": [], "final": [reminder()], "due": DUE}


class Verdict(unittest.TestCase):
    def check(self, engine, events, parser, bare=False, jobs=JOBS_OK):
        turns, prompts = parser(events)
        return cc.verdict(engine, turns, prompts, bare, jobs)

    def test_pass(self):
        status, lines = self.check("pi", pi_events(GOOD1, GOOD2), cc.parse_pi)
        self.assertEqual(status, cc.PASS, lines)

    def test_missing_usage_turn1_fails_without_crash(self):
        status, lines = self.check("pi", pi_events({}, GOOD2), cc.parse_pi)
        self.assertEqual(status, cc.FAIL)
        self.assertIn("turn 1 has no usage", lines[-1])

    def test_missing_usage_turn2_fails(self):
        status, lines = self.check("pi", pi_events(GOOD1, {"input": 5}), cc.parse_pi)
        self.assertEqual(status, cc.FAIL)
        self.assertIn("turn 2 has no usage", lines[-1])

    def test_null_usage_fails(self):
        ev = pi_events(GOOD1, GOOD2)
        ev[-1]["message"]["usage"] = None
        status, _ = self.check("pi", ev, cc.parse_pi)
        self.assertEqual(status, cc.FAIL)

    def test_claude_missing_usage_fails(self):
        ev = [
            {"type": "user", "message": {"content": T1}},
            {"type": "assistant", "message": {"id": "a", "content": [{"type": "text", "text": "hi"}]}},
            {"type": "user", "message": {"content": T2}},
            {"type": "assistant", "message": {"id": "b", "content": [{"type": "text", "text": "ok"}], "usage": {"input_tokens": 3, "cache_read_input_tokens": 9000}}},
        ]
        status, _ = self.check("claude", ev, cc.parse_claude)
        self.assertEqual(status, cc.FAIL)

    def test_false_pass_text_without_job_fails(self):
        # The answer claims a reminder, the cache is fine, but no job was stored.
        status, lines = self.check("pi", pi_events(GOOD1, GOOD2, answer2="Reminder saved for 9:00 UTC!"), cc.parse_pi, jobs={"turn1": [], "final": [], "due": DUE})
        self.assertEqual(status, cc.FAIL)
        self.assertIn("no active reminder job", lines[-1])

    def test_job_count_unreadable_fails(self):
        status, _ = self.check("pi", pi_events(GOOD1, GOOD2), cc.parse_pi, jobs={"turn1": [], "final": None, "due": DUE})
        self.assertEqual(status, cc.FAIL)
        status, _ = self.check("pi", pi_events(GOOD1, GOOD2), cc.parse_pi, jobs=None)
        self.assertEqual(status, cc.FAIL)

    def test_bare_needs_no_job(self):
        status, lines = self.check("pi", pi_events(GOOD1, GOOD2), cc.parse_pi, bare=True, jobs=None)
        self.assertEqual(status, cc.PASS, lines)

    def test_extra_persisted_message_fails(self):
        status, lines = self.check("pi", pi_events(GOOD1, GOOD2, prompts=(T1, "[heimdall frame] " + T2)), cc.parse_pi)
        self.assertEqual(status, cc.FAIL)
        self.assertIn("stored user prompts differ", lines[-1])

    def test_cache_miss_fails(self):
        status, lines = self.check("pi", pi_events(GOOD1, {"input": 9500, "cacheRead": 0, "cacheWrite": 500}), cc.parse_pi)
        self.assertEqual(status, cc.FAIL)
        self.assertIn("under", lines[-1])


def codex_events(extra=None, usage2=None):
    def rec(turn, resp, inp, cached):
        return {"type": "token_usage_record", "payload": {"turn_id": turn, "response_id": resp, "usage": {"input_tokens": inp, "cached_input_tokens": cached}}}

    def msg(role, text):
        return {"type": "response_item", "payload": {"type": "message", "role": role, "content": [{"type": "input_text", "text": text}]}}

    ev = [msg("developer", "rules"), msg("user", "# AGENTS.md instructions for /x\n..."), msg("user", "<environment_context>cwd</environment_context>"),
          msg("user", T1), rec("t1", "r1", 10000, 4000), rec("t1", "r1", 10000, 4000), msg("assistant", "Hello")]
    if extra:
        ev.append(msg("user", extra))
    ev += [msg("user", T2), {"type": "event_msg", "payload": {"type": "token_count", "info": None}}]
    ev.append(rec("t2", "r2", *(usage2 or (10400, 9900))))
    ev.append(msg("assistant", "Saved"))
    return ev


class Codex(unittest.TestCase):
    def test_pass_ignores_codex_own_items_and_duplicate_records(self):
        turns, prompts = cc.parse_codex(codex_events())
        self.assertEqual(prompts, cc.TURNS)
        self.assertEqual([len(t["requests"]) for t in turns], [1, 1])
        status, lines = cc.verdict("codex", turns, prompts, False, JOBS_OK)
        self.assertEqual(status, cc.PASS, lines)

    def test_extra_user_message_fails(self):
        turns, prompts = cc.parse_codex(codex_events(extra="<heimdall_context>chat</heimdall_context>"))
        status, lines = cc.verdict("codex", turns, prompts, False, JOBS_OK)
        self.assertEqual(status, cc.FAIL)
        self.assertIn("3 stored", lines[-1])

    def test_missing_usage_fails(self):
        turns, prompts = cc.parse_codex(codex_events(usage2=(None, None)))
        status, _ = cc.verdict("codex", turns, prompts, False, JOBS_OK)
        self.assertEqual(status, cc.FAIL)


def acp_update(su, **kw):
    return {"jsonrpc": "2.0", "method": "session/update", "params": {"sessionId": "c1", "update": dict(sessionUpdate=su, **kw)}}


def acp_text(text):
    return acp_update("agent_message_chunk", content={"type": "text", "text": text})


def acp_result(rid, inp=None, read=None, write=0, usage=True):
    r = {"stopReason": "end_turn"}
    if usage:
        r["usage"] = {"inputTokens": inp, "outputTokens": 60, "cachedReadTokens": read, "cachedWriteTokens": write, "thoughtTokens": 50, "totalTokens": 1}
    return {"jsonrpc": "2.0", "id": rid, "result": r}


def agy_events(tools2=0, r1=(19700, 15100), r2=(1500, 33500)):
    """`agy acp` stdout as agy 1.5.27 wrote it (probe 2026-12-09): per-turn
    usage in each session/prompt result, uncached input apart from reads."""
    ev = [{"jsonrpc": "2.0", "id": 1, "result": {"protocolVersion": 1}},
          {"jsonrpc": "2.0", "id": 2, "result": {"sessionId": "c1"}},
          acp_update("available_commands_update", availableCommands=[]),
          acp_update("usage_update", used=0, size=1048576),
          acp_text("hi"), acp_result(3, *r1)]
    for i in range(tools2):
        ev.append(acp_text("checking "))
        ev.append(acp_update("tool_call", toolCallId=f"t{i}", name="run_command", kind="execute", status="in_progress"))
        ev.append(acp_update("tool_call_update", toolCallId=f"t{i}", name="run_command", kind="execute", status="completed"))
    ev += [acp_text("ok"), acp_result(4, *r2)]
    return ev


class Agy(unittest.TestCase):
    def test_single_request_turns_pass(self):
        turns, prompts = cc.parse_agy(agy_events())
        self.assertEqual([t["requests"] for t in turns], [[(19700, 15100, 0)], [(1500, 33500, 0)]])
        self.assertEqual([t["answer"] for t in turns], ["hi", "ok"])
        status, lines = cc.verdict("agy", turns, prompts, False, JOBS_OK)
        self.assertEqual(status, cc.PASS, lines)

    def test_handover_end_turn_is_not_a_turn(self):
        ev = agy_events()
        ev.insert(5, acp_result(9, usage=False))  # a steer took the turn over
        turns, _ = cc.parse_agy(ev)
        self.assertEqual(len(turns), 2)

    def test_cold_turn1_partial_reuse_is_inconclusive_not_pass(self):
        # Turn 1 read nothing (22300 uncached); turn 2 read 20300: cold
        # telemetry cannot tell the vendor's own prefix from conversation
        # reuse, so 2000 tokens short of the whole prompt is never a pass.
        turns, prompts = cc.parse_agy(agy_events(r1=(22300, 0), r2=(2400, 20300)))
        status, lines = cc.verdict("agy", turns, prompts, False, JOBS_OK)
        self.assertEqual(status, cc.INCONCLUSIVE, lines)

    def test_tool_turn_is_aggregate_inconclusive_not_pass(self):
        turns, prompts = cc.parse_agy(agy_events(tools2=1))
        self.assertTrue(turns[1]["aggregate"])
        self.assertEqual(turns[1]["answer"], "ok")
        status, lines = cc.verdict("agy", turns, prompts, False, JOBS_OK)
        self.assertEqual(status, cc.INCONCLUSIVE, lines)
        self.assertEqual(cc.EXIT[status], 3)

    def test_low_reuse_fails(self):
        turns, prompts = cc.parse_agy(agy_events(r2=(20000, 15100)))
        status, _ = cc.verdict("agy", turns, prompts, False, JOBS_OK)
        self.assertEqual(status, cc.FAIL)

    def test_missing_usage_fails(self):
        ev = agy_events()
        ev[-1]["result"]["usage"] = {}
        turns, prompts = cc.parse_agy(ev)
        status, _ = cc.verdict("agy", turns, prompts, False, JOBS_OK)
        self.assertEqual(status, cc.FAIL)


class Threshold(unittest.TestCase):
    def verdict(self, engine, u1, u2, bare=True):
        turns, prompts = cc.parse_pi(pi_events(u1, u2))
        return cc.verdict(engine, turns, prompts, bare, None if bare else JOBS_OK)

    def test_real_cold_bare_pi_passes(self):
        # Bare Pi on Contabo: turn 1 wrote 19015 tokens, turn 2 read 18688.
        status, lines = self.verdict("pi", {"input": 315, "cacheRead": 0, "cacheWrite": 18700}, {"input": 420, "cacheRead": 18688, "cacheWrite": 400})
        self.assertEqual(status, cc.PASS, lines)

    def test_real_cold_bare_omp_passes(self):
        # Bare OMP on Contabo: 52737 -> 52617.
        status, lines = self.verdict("omp", {"input": 37, "cacheRead": 0, "cacheWrite": 52700}, {"input": 230, "cacheRead": 52617, "cacheWrite": 300})
        self.assertEqual(status, cc.PASS, lines)

    def test_cold_far_below_whole_fails(self):
        status, lines = self.verdict("pi", {"input": 20000, "cacheRead": 0, "cacheWrite": 0}, {"input": 4000, "cacheRead": 16000, "cacheWrite": 0})
        self.assertEqual(status, cc.FAIL, lines)

    def test_cold_small_prompt_zero_read_fails(self):
        # Codex Round 3: whole 300 made the tight bar negative, so a turn 2
        # that read nothing passed. It must read something, and 85%.
        status, lines = self.verdict("pi", {"input": 300, "cacheRead": 0, "cacheWrite": 0}, {"input": 400, "cacheRead": 0, "cacheWrite": 0})
        self.assertEqual(status, cc.FAIL, lines)

    def test_cold_small_prompt_under_floor_fails(self):
        status, lines = self.verdict("pi", {"input": 300, "cacheRead": 0, "cacheWrite": 0}, {"input": 200, "cacheRead": 200, "cacheWrite": 0})
        self.assertEqual(status, cc.FAIL, lines)

    def test_cold_small_prompt_floor_rounds_up(self):
        # Codex Round 4: 255 / 301 is 84.72% (< 85%), so floor must round up to 256.
        status, lines = self.verdict("pi", {"input": 301, "cacheRead": 0, "cacheWrite": 0}, {"input": 100, "cacheRead": 255, "cacheWrite": 0})
        self.assertEqual(status, cc.FAIL, lines)
        status, lines = self.verdict("pi", {"input": 301, "cacheRead": 0, "cacheWrite": 0}, {"input": 100, "cacheRead": 256, "cacheWrite": 0})
        self.assertEqual(status, cc.PASS, lines)

    def test_warm_turn2_must_read_more_than_turn1(self):
        # Turn 1 read its whole prompt from the cache: turn 2 reading the
        # same amount reused nothing of the conversation.
        status, lines = self.verdict("pi", {"input": 0, "cacheRead": 9000, "cacheWrite": 0}, {"input": 300, "cacheRead": 9000, "cacheWrite": 0})
        self.assertEqual(status, cc.FAIL, lines)


class Reminder(unittest.TestCase):
    def check(self, jobs):
        turns, prompts = cc.parse_pi(pi_events(GOOD1, GOOD2))
        return cc.verdict("pi", turns, prompts, False, jobs)

    def test_confirmed_active_reminder_passes(self):
        status, lines = self.check(JOBS_OK)
        self.assertEqual(status, cc.PASS, lines)

    def test_unconfirmed_draft_fails(self):
        status, lines = self.check({"turn1": [], "final": [reminder(state="draft")], "due": DUE})
        self.assertEqual(status, cc.FAIL, lines)

    def test_job_after_turn1_fails(self):
        status, lines = self.check({"turn1": [reminder(state="draft")], "final": [reminder()], "due": DUE})
        self.assertEqual(status, cc.FAIL, lines)

    def test_wrong_time_fails(self):
        status, lines = self.check({"turn1": [], "final": [reminder(at="2026-12-08T10:00")], "due": DUE})
        self.assertEqual(status, cc.FAIL, lines)

    def test_same_instant_in_another_zone_passes(self):
        status, lines = self.check({"turn1": [], "final": [reminder(at="2026-12-08T11:00", tz="Europe/Kyiv")], "due": DUE})
        self.assertEqual(status, cc.PASS, lines)

    def test_wrong_activity_fails(self):
        status, lines = self.check({"turn1": [], "final": [reminder(prompt="Remind the person to drink water.")], "due": DUE})
        self.assertEqual(status, cc.FAIL, lines)

    def test_notify_text_counts(self):
        status, lines = self.check({"turn1": [], "final": [reminder(kind="notify", text="Time to stretch!")], "due": DUE})
        self.assertEqual(status, cc.PASS, lines)

    def test_extra_unrelated_active_job_fails(self):
        other = ("active", __import__("json").dumps({"name": "x", "schedule": {"every": "1h"}, "tz": "UTC", "prompt": "check mail"}))
        status, lines = self.check({"turn1": [], "final": [reminder(), other], "due": DUE})
        self.assertEqual(status, cc.FAIL, lines)

    def test_leftover_draft_fails(self):
        status, lines = self.check({"turn1": [], "final": [reminder(), reminder(state="draft")], "due": DUE})
        self.assertEqual(status, cc.FAIL, lines)

    def test_recurring_job_fails(self):
        row = ("active", __import__("json").dumps({"name": "s", "schedule": {"cron": ["0 9 * * *"]}, "tz": "UTC", "prompt": "stretch"}))
        status, lines = self.check({"turn1": [], "final": [row], "due": DUE})
        self.assertEqual(status, cc.FAIL, lines)


class JobRows(unittest.TestCase):
    """job_rows reads the scratch database as Heimdall writes it."""

    def db(self, rows):
        import sqlite3
        import tempfile
        work = tempfile.mkdtemp()
        self.addCleanup(__import__("shutil").rmtree, work)
        os.makedirs(work + "/data")
        c = sqlite3.connect(work + "/data/heimdall.db")
        c.execute("CREATE TABLE jobs(id TEXT PRIMARY KEY, name TEXT NOT NULL, state TEXT NOT NULL, def TEXT NOT NULL)")
        for i, (state, d) in enumerate(rows):
            c.execute("INSERT INTO jobs(id,name,state,def) VALUES(?,?,?,?)", (f"j{i}", "stretch", state, d))
        c.commit()
        c.close()
        return work

    def test_confirmed_job_read_from_sqlite_passes(self):
        work = self.db([reminder(), reminder(state="deleted", at="2026-12-08T10:00")])
        ok, detail = cc.reminder_check({"turn1": [], "final": cc.job_rows(work), "due": DUE})
        self.assertTrue(ok, detail)

    def test_draft_read_from_sqlite_fails(self):
        work = self.db([reminder(state="draft")])
        ok, detail = cc.reminder_check({"turn1": [], "final": cc.job_rows(work), "due": DUE})
        self.assertFalse(ok)
        self.assertIn("1 draft", detail)

    def test_missing_database_is_unreadable(self):
        ok, detail = cc.reminder_check({"turn1": [], "final": cc.job_rows("/nonexistent/scratch"), "due": DUE})
        self.assertFalse(ok)
        self.assertIn("not read", detail)


class Shape(unittest.TestCase):
    def test_too_few_turns_fails(self):
        turns, prompts = cc.parse_pi(pi_events(GOOD1, GOOD2, prompts=(T1,)))
        status, _ = cc.verdict("pi", turns, prompts, False, JOBS_OK)
        self.assertEqual(status, cc.FAIL)



# Owner policy gate. Record shapes follow real local records: Pi's system
# message with sections (addendum = --append-system-prompt), Claude's
# api-request-shape entries with system text blocks (written by headless
# -p sessions too), Codex response_item messages with a developer role.
POLICY = "HEIMDALL-POLICY-START-x\nbe the owner's one assistant\nHEIMDALL-POLICY-END-x"
RULES = "Heimdall jobs: synthetic."


def pi_policy_events(addendum, user_extra=""):
    return [
        {"type": "message", "message": {"role": "system", "content": "S", "sections": {"preamble": "P", "addendum": addendum, "project_context": "AGENTS"}}},
        {"type": "message", "message": {"role": "user", "content": T1 + user_extra}},
        {"type": "message", "message": {"role": "assistant", "content": [{"type": "text", "text": "Hi"}], "usage": GOOD1}},
    ]


def claude_policy_events(system_texts, hook=None):
    ev = [{"type": "api-request-shape", "sessionId": "s", "shape": {"system": [{"type": "text", "text": t} for t in system_texts], "tools": []}}]
    if hook:
        ev.append({"type": "attachment", "attachment": {"type": "hook_additional_context", "content": [hook]}})
    ev.append({"type": "user", "message": {"role": "user", "content": T1}})
    return ev


def codex_policy_events(developer, user_extra=""):
    return [
        {"type": "session_meta", "payload": {"base_instructions": {"text": "base"}}},
        {"type": "response_item", "payload": {"type": "message", "role": "developer", "content": [{"type": "input_text", "text": developer}]}},
        {"type": "response_item", "payload": {"type": "message", "role": "user", "content": [{"type": "input_text", "text": T1 + user_extra}]}},
    ]


class Policy(unittest.TestCase):
    def check(self, engine, events, rules=None):
        fails, _ = cc.policy_lines(engine, "t", cc.policy_counts(engine, events, POLICY, rules), len(rules) if rules is not None else None)
        return fails

    def test_pi_addendum_once_passes(self):
        self.assertEqual(self.check("pi", pi_policy_events(POLICY + "\n\n" + RULES), [POLICY + "\n\n" + RULES]), [])

    def test_pi_twice_fails(self):
        self.assertTrue(self.check("pi", pi_policy_events(POLICY + "\n\n" + POLICY + "\n\n" + RULES)))

    def test_pi_missing_fails(self):
        self.assertTrue(self.check("pi", pi_policy_events(RULES)))

    def test_pi_two_flags_fail(self):
        self.assertTrue(self.check("pi", pi_policy_events(POLICY + "\n\n" + RULES), [POLICY, RULES]))

    def test_pi_newest_addendum_counts(self):
        ev = pi_policy_events("old policy\n\n" + RULES)
        ev.append({"type": "message", "message": {"role": "system", "sections": {"addendum": POLICY + "\n\n" + RULES}}})
        ev.append({"type": "message", "message": {"role": "system", "sections": {"cwd": "/x"}}})
        self.assertEqual(self.check("pi", ev), [])

    def test_prompt_copy_fails(self):
        self.assertTrue(self.check("pi", pi_policy_events(POLICY, user_extra="\n" + POLICY)))

    def test_claude_system_once_passes(self):
        self.assertEqual(self.check("claude", claude_policy_events(["You are Claude Code.", "base", POLICY + "\n\n" + RULES])), [])

    def test_claude_hook_copy_fails(self):
        fails = self.check("claude", claude_policy_events(["base", POLICY + "\n\n" + RULES], hook="Pi APPEND_SYSTEM.md, always-on user policy:\n" + POLICY))
        self.assertTrue(any("outside" in f for f in fails), fails)

    def test_claude_no_shape_fails(self):
        self.assertTrue(self.check("claude", claude_policy_events([])[1:]))

    def test_codex_developer_once_passes(self):
        self.assertEqual(self.check("codex", codex_policy_events(POLICY + "\n\n" + RULES)), [])

    def test_codex_duplicate_fails(self):
        ev = codex_policy_events(POLICY + "\n\n" + RULES)
        ev.append({"type": "response_item", "payload": {"type": "message", "role": "developer", "content": [{"type": "input_text", "text": POLICY}]}})
        self.assertTrue(self.check("codex", ev))

    def test_codex_user_copy_fails(self):
        self.assertTrue(self.check("codex", codex_policy_events(POLICY, user_extra=POLICY)))

    def test_omp_cmdline(self):
        self.assertEqual(self.check("omp", [], [POLICY + "\n\n" + RULES]), [])
        self.assertTrue(self.check("omp", [], []))
        self.assertTrue(self.check("omp", [], [POLICY, POLICY]))

    def test_relaunch_cache(self):
        turns = [cc.turn(), cc.turn(), cc.turn()]
        turns[1]["requests"] = [(100, 5000, 50), (80, 6000, 100)]
        turns[2]["requests"] = [(60, 6100, 30)]
        self.assertEqual(cc.relaunch_check("claude", turns)[0], [])
        turns[2]["requests"] = [(5000, 1000, 0)]
        self.assertTrue(cc.relaunch_check("claude", turns)[0])
        self.assertTrue(cc.relaunch_check("claude", turns[:2])[0])

    def test_edit_policy_keeps_markers_and_adds_one_line(self):
        import tempfile
        with tempfile.TemporaryDirectory() as d:
            path = os.path.join(d, "policy.md")
            with open(path, "w") as f:
                f.write(POLICY + "\n")
            before = os.path.getmtime(path)
            cc.edit_policy(path)
            text = cc.canonical(path)
            lines = text.splitlines()
            self.assertEqual(lines[0], POLICY.splitlines()[0])
            self.assertEqual(lines[-1], POLICY.splitlines()[-1])
            self.assertTrue(lines[-2].startswith("HEIMDALL-POLICY-UPDATE-"))
            self.assertGreater(os.path.getmtime(path), before)

    def test_policy_record_employee_claude_agents_first(self):
        import json
        import tempfile
        agents = "AGENTS-TOP\nshared\nAGENTS-BOTTOM"
        with tempfile.TemporaryDirectory() as d:
            files = {}
            for name, body in (("policy.md", POLICY), ("AGENTS.md", agents)):
                files[name] = os.path.join(d, name)
                with open(files[name], "w") as f:
                    f.write(body + "\n")
            for system, want in (([agents + "\n\n" + POLICY + "\n\n" + RULES], cc.PASS), ([POLICY + "\n\n" + agents], cc.FAIL), ([POLICY], cc.FAIL), ([agents + agents + POLICY], cc.FAIL)):
                rec = os.path.join(d, "rec.jsonl")
                with open(rec, "w") as f:
                    for e in claude_policy_events(system):
                        f.write(json.dumps(e) + "\n")
                status, lines = cc.policy_record("claude", rec, files["policy.md"], files["AGENTS.md"])
                self.assertEqual(status, want, lines)

    def test_claude_every_shape_counts(self):
        ev = claude_policy_events(["base", POLICY + "\n\n" + RULES])
        ev.insert(1, {"type": "api-request-shape", "shape": {"system": [{"type": "text", "text": "base"}]}})
        self.assertTrue(self.check("claude", ev))
        ev = claude_policy_events(["base", POLICY + "\n\n" + RULES])
        ev.insert(1, {"type": "api-request-shape", "shape": {"system": [{"type": "text", "text": POLICY + POLICY}]}})
        self.assertTrue(self.check("claude", ev))
        ev = claude_policy_events(["base", POLICY + "\n\n" + RULES])
        ev.insert(1, dict(ev[0]))
        self.assertEqual(self.check("claude", ev), [])

    def gate(self, engine, events, text=POLICY, since=0, stale=(), rules=None):
        fails, _ = cc.policy_check(engine, "t", events, text, rules, since, stale)
        return fails

    def test_omp_committed_system_prompt_and_launch_must_agree(self):
        def head(*parts):
            return {"type": "custom", "customType": "committed-head",
                    "data": {"systemPrompt": list(parts)}}
        launch = [POLICY + "\n\n" + RULES]
        good = head("base", *launch)
        self.assertEqual(self.gate("omp", [good, good], rules=launch), [])
        for events in ([head("old")], [good, head("old")], [head(POLICY, POLICY)],
                       [good, {"type": "message", "message": {"role": "user", "content": POLICY}}],
                       [head(POLICY, cc.HOOK_MARKER)], [dict(good, extra=POLICY)]):
            self.assertTrue(self.gate("omp", events, rules=launch))
        self.assertTrue(self.gate("omp", [good], rules=[RULES]))
        self.assertTrue(self.gate("omp", [good], rules=launch, stale=("base",)))

    def test_marker_only_hook_copy_fails_with_synthetic_policy(self):
        hook = cc.HOOK_MARKER + ", always-on user policy:\nthe live owner policy, not the synthetic one"
        self.assertEqual(self.gate("claude", claude_policy_events(["base", POLICY + "\n\n" + RULES])), [])
        fails = self.gate("claude", claude_policy_events(["base", POLICY + "\n\n" + RULES], hook=hook))
        self.assertTrue(any("prompt-hook" in f for f in fails), fails)
        fails = self.gate("codex", codex_policy_events(POLICY + "\n\n" + RULES, user_extra=hook))
        self.assertTrue(any("prompt-hook" in f for f in fails), fails)
        ev = codex_policy_events(POLICY + "\n\n" + RULES)
        ev.append({"type": "response_item", "payload": {"type": "message", "role": "developer", "content": [{"type": "input_text", "text": hook}]}})
        self.assertTrue(any("prompt-hook" in f for f in self.gate("codex", ev)))
        fails = self.gate("pi", pi_policy_events(POLICY + "\n\n" + RULES, user_extra=hook))
        self.assertTrue(any("prompt-hook" in f for f in fails), fails)

    def test_after_edit_stale_text_fails(self):
        new = POLICY.replace("\nHEIMDALL-POLICY-END-x", "\nHEIMDALL-POLICY-UPDATE-1\nHEIMDALL-POLICY-END-x")
        # Claude, same session: turn 4's shapes alone, after the earlier ones.
        ev = claude_policy_events(["base", POLICY + "\n\n" + RULES])
        since = len(ev)
        ev += claude_policy_events(["base", new + "\n\n" + RULES])
        self.assertEqual(self.gate("claude", ev, new, since, (POLICY,)), [])
        self.assertTrue(self.gate("claude", ev, new, 0, (POLICY,)))
        stale = ev[:since] + claude_policy_events(["base", new + "\n\n" + RULES], hook="hook:\n" + POLICY)
        self.assertTrue(any("earlier policy" in f for f in self.gate("claude", stale, new, since, (POLICY,))))
        resumed = ev[:since] + claude_policy_events(["base", POLICY + "\n\n" + RULES])
        self.assertTrue(self.gate("claude", resumed, new, since, (POLICY,)))
        # Codex: a resumed thread keeps the old developer text.
        self.assertTrue(self.gate("codex", codex_policy_events(POLICY + "\n\n" + RULES), new, stale=(POLICY,)))
        self.assertEqual(self.gate("codex", codex_policy_events(new + "\n\n" + RULES), new, stale=(POLICY,)), [])

    def test_one_line_policy_edit_is_not_stale(self):
        old, new = "one line policy", "HEIMDALL-POLICY-UPDATE-1\none line policy"
        self.assertEqual(self.gate("codex", codex_policy_events(new + "\n\n" + RULES), new, stale=(old,)), [])

    def test_claude_later_shape_with_stale_policy_fails(self):
        new = POLICY.replace("\nHEIMDALL-POLICY-END-x", "\nHEIMDALL-POLICY-UPDATE-1\nHEIMDALL-POLICY-END-x")
        ev = claude_policy_events(["base", new + "\n\n" + RULES])
        # Second api-request-shape in the same turn carries both new and stale POLICY.
        ev.append({"type": "api-request-shape", "shape": {"system": [{"type": "text", "text": new + "\n" + POLICY + "\n\n" + RULES}]}})
        fails = self.gate("claude", ev, new, 0, (POLICY,))
        self.assertTrue(any("earlier policy" in f for f in fails), fails)

    def test_pi_live_flag_without_policy_fails_even_if_old_addendum_had_it(self):
        ev = pi_policy_events(POLICY + "\n\n" + RULES)
        fails = self.check("pi", ev, [RULES])
        self.assertTrue(fails)

    def test_hook_marker_detected_even_when_mentioned_in_canonical_policy(self):
        pol = POLICY + "\nNote: " + cc.HOOK_MARKER + " is legacy."
        hook = cc.HOOK_MARKER + " — always-on policy for this turn:\nbody"
        # Clean run mentioning HOOK_MARKER inside canonical policy still passes.
        self.assertEqual(self.gate("claude", claude_policy_events(["base", pol + "\n\n" + RULES]), pol), [])
        self.assertEqual(self.gate("codex", codex_policy_events(pol + "\n\n" + RULES), pol), [])
        # Hook attachment outside policy channel must still fail.
        fails = self.gate("claude", claude_policy_events(["base", pol + "\n\n" + RULES], hook=hook), pol)
        self.assertTrue(any("prompt-hook" in f for f in fails), fails)
        ev = codex_policy_events(pol + "\n\n" + RULES)
        ev.append({"type": "response_item", "payload": {"type": "message", "role": "developer", "content": [{"type": "input_text", "text": hook}]}})
        fails = self.gate("codex", ev, pol)
        self.assertTrue(any("prompt-hook" in f for f in fails), fails)

    def test_claude_cached_relaunch_resolves_shape_by_hash(self):
        ev = [
            {"type": "api-request-shape", "shapeHash": "h1", "shape": {"system": [{"type": "text", "text": POLICY + "\n\n" + RULES}]}},
            {"type": "api-request", "shapeHash": "h1"},
        ]
        since = len(ev)
        # Turn 3 reuses shapeHash h1 without emitting a duplicate api-request-shape.
        ev.append({"type": "api-request", "shapeHash": "h1"})
        self.assertEqual(self.gate("claude", ev, POLICY, since), [])
        # Unknown/missing shape still fails.
        self.assertTrue(self.gate("claude", [{"type": "api-request", "shapeHash": "missing"}], POLICY, 0))

    def test_pi_relaunch_checks_turn1_whole_prompt_prefix(self):
        turns = [cc.turn(), cc.turn(), cc.turn()]
        turns[0]["requests"] = [(43680, 0, 0)]
        turns[1]["requests"] = [(220, 43520, 0), (5707, 43520, 0)]
        turns[2]["requests"] = [(5700, 43520, 0)]
        self.assertEqual(cc.relaunch_check("pi", turns)[0], [])
        turns[2]["requests"] = [(40000, 1000, 0)]
        self.assertTrue(cc.relaunch_check("pi", turns)[0])


if __name__ == "__main__":
    unittest.main()
