# The owner's page

Owner, 2026-12-23: on his private command center page
([command-dashboard](https://github.com/misunders2d/command-dashboard)) he can
type a request to Bezos and answer a task's open question. This is the
Heimdall half. Off unless `owner_page` is configured; without it no socket
exists and nothing else changes.

## What it is

`tailscale serve` passes one path of the page's address, `/send`, straight to
a Unix socket in Heimdall, `<data_dir>/owner-page/send.sock` (directory 0700,
socket 0600, Heimdall's own user). The dashboard's web process has no part in
it: it stays read-only and has no access to Heimdall. There is no new process,
port, token or queue.

It takes two things and nothing else:

- **A new request** is the owner's own live message in his private Telegram
  chat with the bot. It goes through the same admission, durable inbox and
  conversation as a typed one, and the answer comes in that chat.
- **An answer** goes to one exact question (`question_id` from the task
  export), through the same call as a reply in Telegram. The first answer
  counts. If the task has meanwhile asked something else, was answered or is
  closed, nothing is sent and he is told so.

Both leave a copy of his words in the Telegram chat ("From your command
center: …"), so nothing can be sent as him without him seeing it.

## Who may send

Every request must pass all of these. Otherwise it is refused, and the log
says why, never with the text.

1. **From tailscaled.** The kernel (`SO_PEERCRED`) must name the same process
   behind the connection as behind tailscaled's own socket,
   `/run/tailscale/tailscaled.sock`, running as Heimdall's user (root in
   production). So a local process cannot send the headers below itself. The
   check does not look at the binary, so a Tailscale package upgrade does not
   break it. If tailscaled cannot be identified, nobody gets in.
2. **His Tailscale login**, exactly one `Tailscale-User-Login`, equal to
   `owner_page.login`. Tailscale sets it and removes any copy the client sent.
   Funnel (public) requests and tagged machines have none and are refused.
3. **From another device.** Requests from this machine's own addresses are
   refused, so a program on the hub cannot go around through the page's
   address.
4. **From the page.** The host and `Origin` must be `owner_page.origin`, the
   browser must call it `same-origin`, and the body must be
   `application/json`. Another site's form or script fails at least one.
5. **An owner now.** `owner_page.owner` must have a private chat with the bot,
   and the access files must name them an owner at that moment. The page has
   no list of its own.

**The limit:** Tailscale proves the device's login, not the person. A program
on one of the owner's own devices that is signed in to his tailnet can send
the same request his browser sends. Accepted for this
version (Bezos, 2026-12-23); the copy in Telegram makes it visible.

## Contract

`GET` answers `ready` when a request would be taken now. `POST` takes
`{"id","text","question"}`: `id` is 16–64 letters, digits or `-`, kept over
retries of the same text; `text` is up to 4,000 characters; `question` is
empty for a new request. Unknown fields are refused. The reply is
`{"result","message"}`; `message` is for the person.

| Result | Status | Meaning |
|---|---|---|
| `ready` | 200 | `GET` only |
| `received` | 200 | stored, and its copy is queued; for a request, its row was found in the inbox |
| `refused` | 422 | his to change: empty, too long, a chat command, a bare yes or no, a sign-in link |
| `closed` | 409 | the question takes no answer any more |
| `unfinished` | 503 | taken, but its copy could not be queued; sending again adds the copy and runs nothing twice |
| `denied` | 403 | one of the checks 1–4 failed |
| `unavailable` | 503 | starting, no private chat, not an owner now, or not stored |

A request runs once. Its message ID is made from `id` and the text, so a
double click or a retry finds the first one, and other words are never taken
for a repeat.

**The message ID** starts with `page:`. No Telegram message has it, so replies
to it are sent as ordinary messages and reactions to it are not offered. The
copy is queued after the request is stored, once, under the same ID. The other
order (post the copy first, use its ID) was not taken: a request would then
depend on Telegram being reachable, and a crash between the two steps would
leave a copy of something that was never accepted, or a second copy.

Chat commands stay in the chat: `stop`, `!work …`, engine choices and a bare
"yes" act on what the chat shows, which the page does not.

## Setup

```json
"owner_page": {
  "origin": "https://<host>.<tailnet>.ts.net:9443",
  "login": "<his Tailscale login>",
  "owner": "telegram:<his numeric id>"
}
```

Add the block only once this version runs: an older one refuses a config with
an unknown key and does not start. Then, on the hub (Tailscale 1.94 or newer):

```sh
tailscale serve --bg --https=9443 --set-path=/send unix:/var/lib/heimdall/owner-page/send.sock
```

Off again: `tailscale serve --https=9443 --set-path=/send off`, remove the
block, restart. Remove the block before going back to an older version.
