// Heimdall turn context for Pi (checked live on Pi 1.8.0: a user message's
// timestamp and text are equal in message_end and context_with_system).
// Each user message Heimdall delivered has a staged handover (prompt +
// context). Every model request gets a request-local copy of the
// transcript where each remembered user message carries its context as an
// extra text part:
//   - never persisted: the session journal, Memento recall and transcript
//     capture see only the person's own text;
//   - the system message and earlier messages stay byte-identical from one
//     request to the next, so the provider's prompt cache keeps the prefix
//     (owner: cache miss is unacceptable). Nothing here touches messages[0];
//   - untrusted history stays in the user role, out of the system prompt.
// Identity: Pi user messages carry no ID (role, content, timestamp only), so
// each user message that ends in this process is recorded in order, with its
// context or none. A request's user messages pair with the records from the
// newest back: same timestamp and text, and order among equal ones, so two
// identical messages never share a context. Messages from before this
// process pair with nothing and go out as stored.
// Caps (UTF-8 bytes, entries) are decided once, as a message ends: a context
// that does not fit is never attached, on any request. Room is made only by
// forgetting records the last live request no longer contained (compacted
// away); a context still in the transcript is never forgotten.
import { readdirSync, readFileSync, unlinkSync } from "node:fs";
import { join } from "node:path";
import { createHash } from "node:crypto";
import { Buffer } from "node:buffer";

const maxEntries = 256;
const maxBytes = 256 * 1024;
const maxRecords = 4096;

type Entry = { seq: number; key: string; context?: string; bytes: number };

function textOf(content: any): string {
  return typeof content === "string" ? content : (content ?? []).filter((p: any) => p?.type === "text").map((p: any) => p.text).join("");
}

function sha(text: string): string {
  return createHash("sha256").update(text).digest("hex");
}

function keyOf(message: any): string {
  return String(message?.timestamp ?? "") + ":" + sha(textOf(message?.content));
}

export default function (pi: any) {
  const dir = process.env.HD_CONTEXT_DIR;
  let records: Entry[] = [];
  let next = 0;
  let entries = 0;
  let bytes = 0;
  // The last live request: the newest record it saw, and the records it held.
  let seen = -1;
  let active = new Set<number>();

  const forgetInactive = () => {
    records = records.filter((r) => {
      if (r.seq > seen || active.has(r.seq)) return true;
      if (r.context !== undefined) {
        entries--;
        bytes -= r.bytes;
      }
      return false;
    });
  };

  pi.on("message_end", (event: any) => {
    const message = event.message;
    if (!dir || message?.role !== "user") return;
    const text = textOf(message.content);
    const record: Entry = { seq: next++, key: keyOf(message), bytes: 0 };
    const prefix = sha(text) + "-";
    for (const name of readdirSync(dir).sort()) {
      if (!name.startsWith(prefix) || !name.endsWith(".json")) continue;
      const path = join(dir, name);
      const entry = JSON.parse(readFileSync(path, "utf8"));
      if (entry.prompt !== text) continue;
      unlinkSync(path);
      if (entry.context) {
        const n = Buffer.byteLength(entry.context, "utf8");
        if (entries + 1 > maxEntries || bytes + n > maxBytes) forgetInactive();
        if (entries + 1 <= maxEntries && bytes + n <= maxBytes) {
          record.context = entry.context;
          record.bytes = n;
          entries++;
          bytes += n;
        }
      }
      break;
    }
    if (records.length >= maxRecords) forgetInactive();
    records.push(record);
  });

  pi.on("context_with_system", (event: any) => {
    if (!records.length) return;
    const messages = event.messages;
    const pair: Entry[] = new Array(messages.length);
    let j = records.length - 1;
    let newest = false;
    for (let i = messages.length - 1; i >= 0 && j >= 0; i--) {
      if (messages[i]?.role !== "user") continue;
      const key = keyOf(messages[i]);
      let k = j;
      while (k >= 0 && records[k].key !== key) k--;
      if (k < 0) continue; // from before this process
      if (k === records.length - 1) newest = true;
      pair[i] = records[k];
      j = k - 1;
    }
    if (newest) {
      // A live request (it holds the newest message): what it does not
      // hold may be forgotten when room is needed.
      seen = records[records.length - 1].seq;
      active = new Set(pair.filter(Boolean).map((r) => r.seq));
    }
    let changed = false;
    const out = messages.map((message: any, i: number) => {
      const context = pair[i]?.context;
      if (context === undefined) return message;
      changed = true;
      const part = { type: "text", text: "\n\n<heimdall_context>\n" + context.replaceAll("</heimdall_context", "(/heimdall_context") + "\n</heimdall_context>" };
      const content = typeof message.content === "string" ? [{ type: "text", text: message.content }, part] : [...message.content, part];
      return { ...message, content };
    });
    return changed ? { messages: out } : undefined;
  });
}
