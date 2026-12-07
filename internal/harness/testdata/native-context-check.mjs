// Behaviour check for native-context.ts (run by TestNativeContextBehaviour):
// node --experimental-strip-types native-context-check.mjs <native-context.ts>
// Drives the extension as Pi does: message_end for each user message, then
// context_with_system for each request, and checks that earlier messages
// never change from one request to the next. Exit 0 pass, 1 fail.
import { mkdtempSync, writeFileSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { createHash } from "node:crypto";
import { pathToFileURL } from "node:url";
import { isDeepStrictEqual } from "node:util";

const [extPath] = process.argv.slice(2);
const failures = [];
const fail = (name, why) => failures.push(`${name}: ${why}`);
const sha = (s) => createHash("sha256").update(s).digest("hex");
const mod = await import(pathToFileURL(extPath).href);
let seq = 0;

function session() {
  const dir = mkdtempSync(join(tmpdir(), "hd-context-"));
  process.env.HD_CONTEXT_DIR = dir;
  const handlers = {};
  mod.default({ on: (name, fn) => (handlers[name] = fn) });
  const transcript = [{ role: "system", content: "SYSTEM" }];
  let last = null;
  return {
    dir,
    transcript,
    // A user message Heimdall delivered with context (or none), then its answer.
    say(text, context, timestamp = 1000 + seq) {
      if (context !== undefined) writeFileSync(join(dir, `${sha(text)}-${String(seq++).padStart(20, "0")}-x.json`), JSON.stringify({ prompt: text, context }));
      const m = { role: "user", content: text, timestamp };
      handlers.message_end({ message: m });
      transcript.push(m);
    },
    answer(text) {
      transcript.push({ role: "assistant", content: [{ type: "text", text }] });
    },
    // One request: what was sent, after checking the previous request's
    // messages are still byte-identical at the front.
    request(name, messages = transcript) {
      const r = handlers.context_with_system({ messages: [...messages] });
      const sent = r ? r.messages : messages;
      if (last && messages === transcript) {
        const n = last.length;
        if (!isDeepStrictEqual(sent.slice(0, n), last)) fail(name, "an earlier message changed between requests (prefix cache bust)");
      }
      if (messages === transcript) last = structuredClone(sent);
      return sent;
    },
    // Pi compacted: the dropped messages were summarized away (Pi names
    // them in session_before_compact, then confirms with session_compact),
    // the transcript now holds the kept ones, and a new prefix starts here.
    compacted(dropped) {
      handlers.session_before_compact?.({ preparation: { messagesToSummarize: dropped, turnPrefixMessages: [] } });
      handlers.session_compact?.({ compactionEntry: {}, reason: "threshold" });
      last = null;
    },
    // A compaction another extension cancelled: nothing is confirmed.
    compactionCancelled(dropped) {
      handlers.session_before_compact?.({ preparation: { messagesToSummarize: dropped, turnPrefixMessages: [] } });
    },
    close() {
      rmSync(dir, { recursive: true, force: true });
    },
  };
}

const contextOf = (m) => {
  if (typeof m.content === "string") return undefined;
  const t = m.content.map((p) => p.text).join("");
  const i = t.indexOf("<heimdall_context>\n");
  return i < 0 ? undefined : t.slice(i + 19, t.lastIndexOf("\n</heimdall_context>"));
};

// 1. Many contexts in a warm worker: the earliest are never evicted while
// still in the transcript, and the caps hold.
{
  const s = session();
  let sent;
  for (let i = 0; i < 300; i++) {
    s.say(`message ${i}`, `context ${i} ` + "x".repeat(1024));
    sent = s.request("active-prefix");
    s.answer(`answer ${i}`);
  }
  const attached = sent.filter((m) => m.role === "user" && contextOf(m) !== undefined);
  if (contextOf(sent[1])?.startsWith("context 0 ") !== true) fail("active-prefix", "the first message lost its context while still in the transcript");
  const total = attached.reduce((n, m) => n + Buffer.byteLength(contextOf(m), "utf8"), 0);
  if (attached.length > 256 || total > 256 * 1024) fail("active-prefix", `caps exceeded: ${attached.length} entries, ${total} bytes`);
  // Compaction drops the oldest messages: their room is reused, and the
  // messages kept are unchanged.
  const dropped = s.transcript.slice(1, 1 + 2 * 250);
  const kept = [s.transcript[0], ...s.transcript.slice(1 + 2 * 250)];
  s.transcript.length = 0;
  s.transcript.push(...kept);
  s.compacted(dropped);
  const first = s.request("compaction");
  if (contextOf(first[1]) === undefined) fail("compaction", "a kept message lost its context");
  s.say("after compaction", "fresh context");
  const after = s.request("compaction");
  if (contextOf(after[after.length - 1]) !== "fresh context") fail("compaction", "a context after compaction was not attached");
  s.close();
}

// 2. Two user messages with the same timestamp and text keep their own
// contexts, and the first never changes when the second arrives.
{
  const s = session();
  s.say("same", "first context", 5000);
  s.request("collision");
  s.answer("ok");
  s.say("same", "second context", 5000);
  const sent = s.request("collision");
  const users = sent.filter((m) => m.role === "user").map(contextOf);
  if (!isDeepStrictEqual(users, ["first context", "second context"])) fail("collision", `contexts ${JSON.stringify(users)}`);
  s.close();
}

// 3. The byte cap is UTF-8 bytes, and holds for a single oversized context:
// it is never attached, on any request.
{
  const s = session();
  s.say("big", "y".repeat(300 * 1024));
  let sent = s.request("single-oversized");
  if (contextOf(sent[1]) !== undefined) fail("single-oversized", "a 300 KiB context was attached");
  s.answer("ok");
  const wide = "é".repeat(100000); // 200000 bytes, 100000 UTF-16 units
  s.say("wide 1", wide);
  s.request("utf8");
  s.answer("ok");
  s.say("wide 2", wide);
  sent = s.request("utf8");
  const total = sent.filter((m) => m.role === "user").map(contextOf).filter((c) => c !== undefined).reduce((n, c) => n + Buffer.byteLength(c, "utf8"), 0);
  if (total > 256 * 1024) fail("utf8", `${total} UTF-8 bytes of context attached`);
  s.close();
}

// 4. Messages from before this process go out as stored, and a request
// that is not the live transcript changes nothing remembered.
{
  const s = session();
  s.transcript.push({ role: "user", content: "old", timestamp: 1 }, { role: "assistant", content: [{ type: "text", text: "old answer" }] });
  s.say("new", "new context");
  let sent = s.request("resumed");
  if (contextOf(sent[1]) !== undefined || contextOf(sent[3]) !== "new context") fail("resumed", "contexts misplaced on a resumed session");
  s.request("other-list", [{ role: "system", content: "SUMMARY" }]);
  sent = s.request("resumed");
  if (contextOf(sent[3]) !== "new context") fail("other-list", "a different request list lost a context");
  s.close();
}

// 5. An extension's filtered request (only the newest message) between two
// full ones, under byte pressure: the full transcript returns unchanged.
// The older message keeps its context; the new one that does not fit is
// refused, not made room for by evicting an attached context. Room comes
// back only when Pi confirms a compaction (a cancelled one frees nothing).
{
  const s = session();
  s.say("old", "o".repeat(200 * 1024));
  s.request("filtered-then-full");
  s.answer("ok");
  s.say("mid", "m");
  s.request("filtered-then-full", [s.transcript[0], s.transcript[s.transcript.length - 1]]);
  s.answer("ok");
  s.say("pressure", "p".repeat(100 * 1024));
  let sent = s.request("filtered-then-full");
  if (contextOf(sent[1]) === undefined) fail("filtered-then-full", "the older message lost its context after a filtered request");
  if (contextOf(sent[sent.length - 1]) !== undefined) fail("filtered-then-full", "a context over the byte cap was attached");
  s.answer("ok");
  s.compactionCancelled(s.transcript.slice(1, 3));
  s.say("after cancel", "c".repeat(100 * 1024));
  sent = s.request("filtered-then-full");
  if (contextOf(sent[1]) === undefined || contextOf(sent[sent.length - 1]) !== undefined) fail("filtered-then-full", "a cancelled compaction freed room");
  s.answer("ok");
  const dropped = s.transcript.slice(1, 3);
  const kept = [s.transcript[0], ...s.transcript.slice(3)];
  s.transcript.length = 0;
  s.transcript.push(...kept);
  s.compacted(dropped);
  s.request("filtered-then-full");
  s.say("after compaction", "a".repeat(100 * 1024));
  sent = s.request("filtered-then-full");
  if (contextOf(sent[sent.length - 1]) === undefined) fail("filtered-then-full", "room was not reclaimed after a confirmed compaction");
  s.close();
}

// 6. Two user messages with the same timestamp and text, and a filtered
// request that keeps only the older one. Matched by object identity, it
// carries its own context; as a copy (no identity), which of the two it
// is cannot be told, so neither context is attached rather than a wrong
// one. The next full request pairs both again, in order, also as copies.
{
  const s = session();
  s.say("twin", "older context", 7000);
  s.request("filtered-twin");
  s.answer("ok");
  s.say("twin", "newer context", 7000);
  const older = s.transcript[1];
  let sent = s.request("filtered-twin", [s.transcript[0], older]);
  if (contextOf(sent[1]) !== "older context") fail("filtered-twin", `same object got ${JSON.stringify(contextOf(sent[1]))}`);
  sent = s.request("filtered-twin", [s.transcript[0], structuredClone(older)]);
  if (contextOf(sent[1]) !== undefined) fail("filtered-twin", `an ambiguous copy got ${JSON.stringify(contextOf(sent[1]))}`);
  sent = s.request("filtered-twin");
  let users = sent.filter((m) => m.role === "user").map(contextOf);
  if (!isDeepStrictEqual(users, ["older context", "newer context"])) fail("filtered-twin", `full request contexts ${JSON.stringify(users)}`);
  sent = s.request("filtered-twin-copies", structuredClone(s.transcript));
  users = sent.filter((m) => m.role === "user").map(contextOf);
  if (!isDeepStrictEqual(users, ["older context", "newer context"])) fail("filtered-twin", `full copied request contexts ${JSON.stringify(users)}`);
  s.close();
}

if (failures.length) {
  console.log(failures.join("\n"));
  process.exit(1);
}
console.log("ok");
