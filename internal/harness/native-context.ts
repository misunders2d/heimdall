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
// that does not fit is never attached, on any request. An attached context
// is kept for the worker's life: a request that holds fewer messages (an
// extension's filtered or windowed list) never frees room, because the full
// transcript returns on the next request and its earlier messages must not
// change. Room is reclaimed only on Pi's confirmed compaction: the user
// messages session_before_compact named for summarizing are forgotten when
// session_compact reports that compaction saved (a cancelled or failed one
// frees nothing).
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
  // Keys of the user messages the pending compaction summarizes away.
  let summarized: string[] = [];

  const forget = (r: Entry) => {
    if (r.context !== undefined) {
      entries--;
      bytes -= r.bytes;
    }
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
        // At a cap the new context is refused; nothing attached is evicted.
        if (entries + 1 <= maxEntries && bytes + n <= maxBytes) {
          record.context = entry.context;
          record.bytes = n;
          entries++;
          bytes += n;
        }
      }
      break;
    }
    if (records.length >= maxRecords) {
      // Only a record without context goes: it changes no request.
      const i = records.findIndex((r) => r.context === undefined);
      if (i < 0) return;
      records.splice(i, 1);
    }
    records.push(record);
  });

  pi.on("session_before_compact", (event: any) => {
    const p = event?.preparation ?? {};
    summarized = [...(p.messagesToSummarize ?? []), ...(p.turnPrefixMessages ?? [])].filter((m: any) => m?.role === "user").map(keyOf);
  });

  pi.on("session_compact", () => {
    // Compaction saved: the summarized messages left the transcript. They
    // are the oldest, so each pairs with the oldest unpaired record of its key.
    const gone = new Set<number>();
    let j = 0;
    for (const key of summarized) {
      let k = j;
      while (k < records.length && records[k].key !== key) k++;
      if (k >= records.length) continue; // from before this process
      gone.add(k);
      j = k + 1;
    }
    summarized = [];
    records = records.filter((r, i) => {
      if (!gone.has(i)) return true;
      forget(r);
      return false;
    });
  });

  pi.on("context_with_system", (event: any) => {
    if (!records.length) return;
    const messages = event.messages;
    const pair: Entry[] = new Array(messages.length);
    let j = records.length - 1;
    for (let i = messages.length - 1; i >= 0 && j >= 0; i--) {
      if (messages[i]?.role !== "user") continue;
      const key = keyOf(messages[i]);
      let k = j;
      while (k >= 0 && records[k].key !== key) k--;
      if (k < 0) continue; // from before this process
      pair[i] = records[k];
      j = k - 1;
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
