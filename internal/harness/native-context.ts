// Heimdall turn context for Pi (checked live on Pi 1.8.0). Each user message
// Heimdall delivered has a staged handover (prompt + context). On the
// message's message_end the context is remembered, keyed by the message's
// timestamp and text hash (equal in message_end and context_with_system).
// Every model request then gets a request-local copy of the transcript
// where each remembered user message carries its context as an extra text
// part:
//   - never persisted: the session journal, Memento recall and transcript
//     capture see only the person's own text;
//   - the system message and earlier messages stay byte-identical from one
//     request to the next, so the provider's prompt cache keeps the prefix
//     (owner: cache miss is unacceptable). Nothing here touches messages[0]
//     and the map is never cleared at a run start;
//   - untrusted history stays in the user role, out of the system prompt.
// The map is bounded (oldest first out); a message whose context was
// evicted, or that predates this process, goes out as stored.
import { readdirSync, readFileSync, unlinkSync } from "node:fs";
import { join } from "node:path";
import { createHash } from "node:crypto";

const maxEntries = 256;
const maxBytes = 256 * 1024;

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
  const contexts = new Map<string, string>();
  let bytes = 0;
  const remember = (key: string, context: string) => {
    const old = contexts.get(key);
    if (old !== undefined) {
      bytes -= old.length;
      contexts.delete(key);
    }
    contexts.set(key, context);
    bytes += context.length;
    while (contexts.size > maxEntries || (bytes > maxBytes && contexts.size > 1)) {
      const [first, value] = contexts.entries().next().value as [string, string];
      contexts.delete(first);
      bytes -= value.length;
    }
  };
  pi.on("message_end", (event: any) => {
    const message = event.message;
    if (!dir || message?.role !== "user") return;
    const text = textOf(message.content);
    const prefix = sha(text) + "-";
    for (const name of readdirSync(dir).sort()) {
      if (!name.startsWith(prefix) || !name.endsWith(".json")) continue;
      const path = join(dir, name);
      const entry = JSON.parse(readFileSync(path, "utf8"));
      if (entry.prompt !== text) continue;
      unlinkSync(path);
      if (entry.context) remember(keyOf(message), entry.context);
      break;
    }
  });
  pi.on("context_with_system", (event: any) => {
    if (!contexts.size) return;
    let changed = false;
    const messages = event.messages.map((message: any) => {
      if (message?.role !== "user") return message;
      const context = contexts.get(keyOf(message));
      if (context === undefined) return message;
      changed = true;
      const part = { type: "text", text: "\n\n<heimdall_context>\n" + context.replaceAll("</heimdall_context", "(/heimdall_context") + "\n</heimdall_context>" };
      const content = typeof message.content === "string" ? [{ type: "text", text: message.content }, part] : [...message.content, part];
      return { ...message, content };
    });
    return changed ? { messages } : undefined;
  });
}
