#!/usr/bin/env python3
"""Unit tests for deploy/contabo/cache-check.py (parsers and verdict only;
no engine runs). python3 deploy/contabo/tests/test-cache-check.py"""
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


class Verdict(unittest.TestCase):
    def check(self, engine, events, parser, bare=False, jobs=(0, 1)):
        turns, prompts = parser(events)
        return cc.verdict(engine, turns, prompts, bare, list(jobs) if jobs is not None else None)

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
        status, lines = self.check("pi", pi_events(GOOD1, GOOD2, answer2="Reminder saved for 9:00 UTC!"), cc.parse_pi, jobs=(0, 0))
        self.assertEqual(status, cc.FAIL)
        self.assertIn("no reminder job", lines[-1])

    def test_job_count_unreadable_fails(self):
        status, _ = self.check("pi", pi_events(GOOD1, GOOD2), cc.parse_pi, jobs=(0, None))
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
        status, lines = cc.verdict("codex", turns, prompts, False, [0, 1])
        self.assertEqual(status, cc.PASS, lines)

    def test_extra_user_message_fails(self):
        turns, prompts = cc.parse_codex(codex_events(extra="<heimdall_context>chat</heimdall_context>"))
        status, lines = cc.verdict("codex", turns, prompts, False, [0, 1])
        self.assertEqual(status, cc.FAIL)
        self.assertIn("3 stored", lines[-1])

    def test_missing_usage_fails(self):
        turns, prompts = cc.parse_codex(codex_events(usage2=(None, None)))
        status, _ = cc.verdict("codex", turns, prompts, False, [0, 1])
        self.assertEqual(status, cc.FAIL)


def agy_events(steps2=1, r2=(40000, 30000)):
    ev = [{"event": "step_update", "step_update": {"step_type": "agent_response", "step_index": 1}},
          {"event": "result", "result": {"usage": {"input_tokens": 22000, "cache_read_tokens": 0}, "response": "hi"}}]
    for i in range(steps2):
        ev.append({"event": "step_update", "step_update": {"step_type": "agent_response", "step_index": 10 + i}})
    ev.append({"event": "result", "result": {"usage": {"input_tokens": r2[0], "cache_read_tokens": r2[1]}, "response": "ok"}})
    return ev


class Agy(unittest.TestCase):
    def test_single_request_uses_delta(self):
        turns, prompts = cc.parse_agy(agy_events(r2=(23000, 21000)))
        self.assertEqual(turns[1]["requests"], [(1000, 21000, None)])
        status, lines = cc.verdict("agy", turns, prompts, False, [0, 1])
        self.assertEqual(status, cc.PASS, lines)

    def test_multi_request_turn_is_inconclusive_not_pass(self):
        turns, prompts = cc.parse_agy(agy_events(steps2=4, r2=(37000, 9000)))
        status, lines = cc.verdict("agy", turns, prompts, False, [0, 1])
        self.assertEqual(status, cc.INCONCLUSIVE, lines)
        self.assertEqual(cc.EXIT[status], 3)

    def test_missing_usage_fails(self):
        ev = agy_events()
        ev[-1]["result"]["usage"] = {}
        turns, prompts = cc.parse_agy(ev)
        status, _ = cc.verdict("agy", turns, prompts, False, [0, 1])
        self.assertEqual(status, cc.FAIL)


class Shape(unittest.TestCase):
    def test_too_few_turns_fails(self):
        turns, prompts = cc.parse_pi(pi_events(GOOD1, GOOD2, prompts=(T1,)))
        status, _ = cc.verdict("pi", turns, prompts, False, [0, 1])
        self.assertEqual(status, cc.FAIL)


if __name__ == "__main__":
    unittest.main()
