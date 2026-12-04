# Heimdall

Employee turns run on Sergey's existing harness installs and logins. Employees
never log in to a harness; there is no second login. Any engine with an
employee boundary (OMP, Codex, Claude, Pi) can serve them with the same
capability set: the caller's own Mellanni (and entitled Linear) MCP, shared
skills, no owner tools, Memento off ([employee engines](docs/employee-engines.md)).
`employee_harnesses` defaults to `[]`; list an engine only after its hub probe
passes. Codex stays off until its sandbox probe passes.

A thin, reliable message router between chat interfaces and agent
harnesses. Heimdall receives a message, attaches the caller identity its
interface verified, picks a harness (OMP, Codex, Claude, Pi or AGY), runs
the turn in that conversation's native session, steers the running turn
with mid-turn messages, and delivers the reply back to the same chat.
It also keeps owner tasks as durable commitments that survive restarts
(DBOS + SQLite, [docs/durable.md](docs/durable.md)); the hub is the only
orchestrator of owner tasks. Hooks in [deploy/t3-intake](deploy/t3-intake/README.md)
track each owner request in a T3 thread as a task.

Goal (owner, 2026-11-10): Heimdall is the gateway. Harnesses stay
unconstrained except by their own tool guards and limits. Switching harness
or provider must not affect jobs, reminders, tasks or memory.

```
Telegram ─┐                      ┌─ OMP
Slack    ─┼─► Heimdall ──────────┼─ Codex
Future UI─┤  (identity, harness, ├─ Claude
local CLI ┘   session, delivery) └─ Pi / AGY
```

Heimdall does not do memory (use [Memento](https://github.com/misunders2d/memento)),
agent-to-agent work (use [AgentNet](https://github.com/misunders2d/agentnet)),
business connectors or tool restrictions (each harness's native configuration).

**Status:** Telegram and Slack interfaces, durable queues, caller identity,
native sessions, steering and file delivery are implemented. Slack is tested
against fake Web API/Socket Mode servers and fake native harnesses; the live
Slack window is arranged separately by the orchestrator. The scheduler
(phase 3a) and durable tasks are built. Production runs Heimdall with
durable tasks enabled (`supervisor_review` and
`assistant_work` on, `t3_dispatch` off; all three are off by default in
code). CI runs vet and race tests on every change; engine upgrades are
checked by hand against real harnesses before a release. Owner rule
(2026-11-10): only the main branch may run in production
([INSTALL.md](deploy/contabo/INSTALL.md)). Linux only.

## Build

```sh
CGO_ENABLED=0 go build -o heimdall ./cmd/heimdall   # one static binary
```

## Configure

One JSON file (see [examples/heimdall.example.json](examples/heimdall.example.json)).
Secrets never go in it; interfaces read their tokens from the environment.

| Key | Meaning |
|---|---|
| `data_dir` | SQLite queues and state |
| `retention_days` | days stored message text is kept (default `30`, `0` = forever). The running service then removes the text of finished inbound and outbound messages, their thread context, ended turns' details and group context. IDs, callers, states, timestamps, receipts and job history stay, so dedupe, identity bindings and history keep working. Unfinished rows, live workflow-alert receipts and durable review turns are kept. `durable.db`, harness transcripts, files on disk and backups are not pruned. |
| `mode` | `corporate` or `personal`; Memento is owner-only in both |
| `access_dir` | Pi access files; default `/root/.pi/agent/access`, read by Heimdall before UID drop |
| `owners` | legacy fallback only when `standalone_access: true` on non-hub installs |
| `employee_harnesses` | default `[]`; any of `omp`, `codex`, `claude`, `pi` after native validation |
| `harness_order` | default order, `codex, claude, pi` |
| `max_parallel` | conversations running a turn at once |
| `run_as.owner`, `run_as.employee` | OS `user`, optional working `dir` and `path` for each role |
| `commands.unmentioned` | shared addressing policy; default `["stop","cancel"]`, `["all"]` allows every command, `[]` requires addressing for every command |
| `slack.team_id` | workspace the bot token must belong to; checked with `auth.test` before Socket Mode |
| `slack.dispatch_concurrency` | normal ingress workers, default `8`, range `1`–`128`; one additional reserved control worker |
| `slack.ingress_retry_seconds` | elapsed ingress retry window from durable receipt, default `600`, range `1`–`3600` seconds |
| `slack.event_dedupe_hours` | completed-event dedupe retention, default `72` hours, range `1`–`720`; pending events never pruned |
| `slack.max_file_bytes` | inbound cap per file, default `200000000` (200 MB); downloads also reserve 1 GiB free disk space across concurrent downloads |
| `slack.status_name`, `slack.status_updates` | optional progress display name; set `status_updates: false` to disable progress messages |
| `telegram.bot_username` | the bot the token must belong to; checked with `getMe` before polling |
| `prompt_guard.log_max_bytes` | optional: size of the prompt-injection log before it is rotated to one `.1` file (default 1 MiB, at least 4096) |

Every admitted message is scored with the hub's prompt-injection patterns.
A message the hub would have blocked (score 4 or more) runs unchanged; only
its metadata (score, pattern names, interface, chat, thread, caller and
message ID, never the text) is logged to `<data_dir>/prompt-guard.log`.

Verified identity is required before admission. Hub admission uses Pi's existing
`whitelist.json`, `blacklist.json`, `admins.json`, `identities.json` and
`capabilities.json`: admins (`ADMIN_USER_IDS` plus file admins) first, blacklist
deny next, user OR chat whitelist last. Aliases and canonical/legacy IDs match
Pi. Unknown callers are ignored by the router without storing message text;
logs contain metadata only. Invalid/missing access snapshots fail closed.
Hub owners come from that same admin authority; config `owners` is ignored.
Narrow capabilities reach launch planning but never grant owner authority.
New-caller private notices derive their owner destinations from that same
authority; config owners cannot add hub recipients.

Owner turns run as the owner OS user (root in production) with everything
the native harness setup allows. Employee turns always run as a separate
non-privileged OS user with an environment rebuilt from that account;
Heimdall must run as root to switch to it and refuses employee turns
otherwise. An employee account whose uid is root's or the owner's is
refused at startup and on every turn. No employee login or credential copy is
required or permitted; implementing restricted execution on existing installs
and logins remains the integrator's responsibility.
Employees use Slack. Native readers are confined to shared instructions and
skills and the current turn files. Employee Memento, shell, file writes and
owner connectors are disabled. Each turn receives a disposable access-only
model login lease and a signed Mellanni bearer for its verified Slack caller.
Scheduled employee turns use the live-verified job creator. Set the same
`HEIMDALL_CALLER_TOKEN_KEY` in the Heimdall and Mellanni server environments.
See [employee engines](docs/employee-engines.md) and
[deployment gates](deploy/contabo/INSTALL.md).

`heimdall harnesses -config FILE` shows which harnesses each role's OS user
can launch.

## Run

```sh
HEIMDALL_TELEGRAM_TOKEN=... heimdall run -config heimdall.json   # logs on stderr
```

The token comes only from the environment (Heimdall's own `HEIMDALL_*`
variables never reach a harness) and never appears in logs or errors. If the token belongs
to another bot than `telegram.bot_username`, Heimdall refuses to poll and
exits. It never touches webhooks: a webhook or a second poller on the same
token shows as a logged conflict. Use a separate bot for testing; two
pollers on one token conflict.

On Telegram, a private chat with the bot is always answered. In a group,
commands allowed by `commands.unmentioned` work without addressing. Other
messages must mention `@<bot username>`, reply to one
of its messages, or be later parts of an album whose first part did. It
never answers other group messages; it keeps the recent ones (the newest
1000, scrubbed, files by label only) and shows the newest 40, marked
untrusted, to the group's next turns. With Telegram's privacy mode on, a
group bot receives replies to it and `/command@bot`, but plain mentions may
not reach it: make it a group admin, or turn privacy off in BotFather and
add it to the group again. `/start` shows the help; `/help`, `/status`,
`/stop`, `/cancel`, `/reset` and `/chatid` work too.

The text, else the caption, is used, with the replied-to message as
context. A forward's text is quoted as untrusted context ("Telegram
forwarded message"), never run as a command or taken as the sender's own. Files (the message's and the replied-to message's, up
to 20 MB) are downloaded and copied, when the turn starts, into a directory
of that turn's own owned by its OS user; pictures also reach the harnesses
that take images (Pi, OMP, Claude, Codex) natively. The parts of an album
run as one message. Answers are sent as Telegram Markdown (plain text if
Telegram cannot parse it), cut into parts of 3500 characters. A harness may
react to a message with an emoji, and can send files back by saving them in
its turn's outbox (`out/`, named in its prompt): Heimdall sends up to 5
files of at most 50 MB after the answer. A sidecar `<file>.caption` beside a
file (not counted as a file) is its caption, written like an answer, and
`||text||` is a spoiler: Telegram sends file and caption as one message (a
GIF as an animation); a caption over Telegram's 1024 characters after
formatting follows the bare file as a normal message.

## Shared-chat commands

`commands.unmentioned` applies to Slack channels/threads and Telegram groups.
The default `["stop","cancel"]` admits only the exact standalone control words
`stop`, `cancel`, and their `/stop`, `/stop@<bot>`, `/cancel`, `abort`,
`nevermind` aliases without addressing. Reset, chatid, start, help, status,
harness choice and follow-ups still require a mention (or Telegram reply to
the bot). `["all"]` allows every recognized command without a mention;
`[]` requires addressing for every command. Private chats and DMs always work.
A Telegram `/command@<bot>` is itself addressed to that bot.

Stop remains limited to the running turn's requester or an owner. Cancel
clears the caller's own queued work, including while another caller runs;
only the owner can clear everybody's queue. Reset stops only the caller's
own turn, forgets their bindings, and preserves queued messages.

## Slack live window

```json
"slack": {"team_id": "T_PLACEHOLDER", "max_file_bytes": 200000000},
"commands": {"unmentioned": ["stop", "cancel"]}
```

Use an internal custom Slack app with Socket Mode enabled, an app-level
token with `connections:write`, and bot event subscriptions `message.channels`,
`message.groups`, `message.im`, `message.mpim`. Enable App Home's Messages tab
and invite the bot into the intended channels. No slash-command registration
or interactivity is required. Bot scopes:

`chat:write`, `channels:history`, `groups:history`, `im:history`, `mpim:history`,
`users:read`, `users:read.email`, `files:read`, `files:write`, `reactions:write`,
`im:write`. Owner Slack additionally requires bot scope `im:read` for fresh
1:1 DM verification; default DM privacy does not need that scope.

Set `HEIMDALL_SLACK_BOT_TOKEN` and `HEIMDALL_SLACK_APP_TOKEN` in the launch
environment, then use `heimdall run -config FILE`. Either interface block
may be omitted. Slack refuses a workspace mismatch and locks its data directory.
Hub owners match Pi admin authority by verified Slack email/identity aliases;
whitelisted same-workspace members run as the employee OS user. Slack Connect externals are silent.

Every message, including DMs, replies in its root thread. Shared messages
need a bot mention (`<@bot-user-id>` on the wire), except permitted commands;
replying in a bot thread alone does not address the bot. Non-addressed messages
are bounded ambient context. Live history, stored ambient context and recent
assistant deliveries share one 16000-character budget. Embedded/forwarded
content is untrusted and cannot supply commands or caller identity.

Progress shows phases, tool labels and filtered public thinking summaries
where the native protocol supplies them. Final answers are fresh thread messages,
escaped against pings and chunked with code fences preserved. Stable outbound
row metadata reconciles uncertain posts and retries; delivery remains
at-least-once. Files enter through allowlisted Slack file hosts and leave
through the checked per-turn outbox using Slack's external-upload flow; a
file's `.caption` sidecar becomes the upload's initial comment.

Development uses fakes only. The production app is shared with the hub:
only the orchestrator arranges a live window with a single consumer. Never
connect an additional Socket Mode client during normal hub operation and
never touch `heimdall-live`. Live checks (including token scopes and metadata
visibility) remain unverified until that window. See [parity evidence](docs/slack-parity.md).

### Slack watches

Set the owner’s Slack member ID in the existing `slack` config block:

```json
{
  "team_id": "TEXAMPLE",
  "work_owner_id": "UOWNER"
}
```

Enable `durable.enabled` and `durable.assistant_work`. The ID must resolve to
a current Heimdall owner. On the running host, use the account with access to
Heimdall’s data directory:

```sh
heimdall slack-watch -config /etc/heimdall/config.json work GCREATIVE 'Update existing ad images or videos.' 5m
heimdall slack-watch -config /etc/heimdall/config.json answer CCHANNEL
heimdall slack-watch -config /etc/heimdall/config.json answer DEXAMPLE/1712345678.000001 5m
heimdall slack-watch -config /etc/heimdall/config.json default-delay 5m
heimdall slack-watch -config /etc/heimdall/config.json default-delay
heimdall slack-watch -config /etc/heimdall/config.json show DEXAMPLE/1712345678.000001
heimdall slack-watch -config /etc/heimdall/config.json off DEXAMPLE/1712345678.000001
```

Watch changes take effect on the running service and survive restarts. Use a
conversation ID for the whole conversation, or add the root message timestamp
to set a separate thread rule. A thread rule, including `off`, takes precedence
over the conversation rule. Existing `slack.conversation_work` entries are
defaults where there is no live setting.

In a private chat with Heimdall, the owner can ask “Turn on the Slack watch
for this link with a five-minute delay.” Include the target Slack conversation
or thread link. The owner’s harness needs shell access to the host command.
To change the delay, run `answer` or `work` again with the new duration and
the existing rule for `work`. Watch revisions cancel pending launches and
unsent replies under the old setting.
The owner can also ask “Set the global Slack watch delay to five minutes.”
The shared delay applies to new questions on answer watches without an
explicit delay. Existing queued questions keep their deadline. An `answer`
command without a duration restores inheritance for that watch.

For conversations the owner can see, including groups without the bot, use the
same Socket Mode app's [user event subscriptions](https://docs.slack.dev/apis/events-api/).
Deploy a version with user-event filtering before enabling these subscriptions.
Under Event Subscriptions, subscribe on behalf of users for the requested
conversation types. Under OAuth & Permissions, grant the corresponding **User
Token Scopes**:

| Conversation | User event | User scopes |
|---|---|---|
| Public channel | `message.channels` | `channels:history`, `channels:read` |
| Private channel | `message.groups` | `groups:history`, `groups:read` |
| Group DM | `message.mpim` | `mpim:history`, `mpim:read` |
| One-to-one DM | `message.im` | `im:history`, `im:read` |

Add user scope `chat:write` for attributed replies. Reinstall or authorize the
app as the configured owner and supply the resulting **User OAuth Token** to
the service as `HEIMDALL_SLACK_WORK_USER_TOKEN`. The listener preserves the
owner's verified direct conversation with the bot and discards other
user-authorized events outside active watches before persistence.
For bot-only access, invite the bot to the conversation and grant its
corresponding membership read scope.

A new post by a verified same-workspace member can trigger a turn without a
mention. `work` uses the owner’s normal harness and tools with the configured
rule. `answer` covers questions that call for the owner’s response. In a
shared conversation (channel or group DM) the newest post must address the
owner directly: their Slack mention, or their first name (from the live Slack
display name) used as a direct address, such as “Sergey, …”, “Hi Sergey can
you …” or “…, Sergey?”. Quoted or forwarded text, passing references (“ask
Sergey”, “did you ask @owner?”), names in lists and posts led by someone
else’s mention are skipped without a turn. In the owner’s verified 1:1 DMs
untagged questions are still covered. A work watch still does untagged work
the rule allows, but answers questions on the owner’s behalf only when the
post addresses the owner. Messages to the bot still follow its ordinary
routing.
Coverage uses the conversation’s selected harness or the normal harness order.
It can use general knowledge, the thread, native Memento recall and
read-only Mellanni MCP. If a tool is unavailable, it can ask another configured
harness for evidence through its native delegation tools. The harnesses need
their own connector access. The read-only instruction applies to the original
and delegated turns. Tool permissions come from native harness and connector
configuration. Automatic memory capture stays off in Heimdall’s watch turn.
For Pi and OMP, configure Memento as a native MCP server for these turns.
Their bundled Memento extension disables both capture and its tools under
`MEMENTO_PROCESSING=1`; an independently configured MCP connection can still
expose recall. Enable the read operations in the harness and connector policy
before relying on them for a watch.

Replies go to the original thread and identify the AI assistant. Posts that
need no answer stay silent. The initial shared delay is two minutes from
the Slack post. Supply an optional duration such as `5m` to override it for
that watch. `show` reports the effective delay in seconds.
An owner reply in the same thread, or directly in the same 1:1 DM,
suppresses answer coverage. Heimdall checks before launching and again
before posting. Work watches start immediately unless an explicit delay
is set. With a delay, an owner reply in the same thread before the first
launch skips that request.
`off` prevents new launches and unsent watch
replies. Work already running may still finish its tool actions.

## Use

Commands work the same on every interface:

```
!help              list commands
!status            what is running and queued in this conversation
!which             this conversation's harness, configured model and thinking level
!stop              stop the current turn and clear your queued messages
!cancel            clear your queued messages; the turn keeps running
!reset             your next message here starts fresh native sessions
!chatid            show the conversation's and your IDs as tools see them
!use <harness>     this conversation uses <harness> until !use default (owner only)
!use default       back to the default order (owner only)
!<harness> <msg>   only this message goes to <harness>
!next <msg>        queue as follow-up instead of steering
!jobs, !job …      scheduled jobs (see below)
```

`!which` reads native config under the asking caller's launch home/environment.
For OMP, it reads `modelRoles.default` in `<agent dir>/config.yml` as a simple
YAML block mapping (plain or quoted scalar, with optional comments).
`provider/model:high` shows model `provider/model` and thinking `high`; a model
without a thinking suffix leaves thinking at `default`. OMP's unambiguous
abbreviations (such as `:hi`) display the full level (`high`). Missing, unsupported or
unsafe values also show `default`; AGY remains `default`.
OMP's agent directory override is `PI_CODING_AGENT_DIR`, otherwise
`<launch home>/.omp/agent` (`PI_CONFIG_DIR` can replace `.omp`). Relative agent
overrides resolve from the launch working directory. The canonical
`omp-native-cli.sh` launcher pins this
home-local OMP directory, overriding an inherited Pi directory: `!which` reads
only its literal final unset/export/exec lines, never executes the script, and
never accepts a pinned directory in another caller's home.
This shows configured defaults, not live OMP session overrides or fallback models.
Claude alone can show its last reply's model when its configured model is unset.
OMP directory/selector rules were checked against upstream
[directory source](https://github.com/can1357/oh-my-pi/blob/v18.16.0/packages/utils/src/dirs.ts)
and [selector source](https://github.com/can1357/oh-my-pi/blob/v18.16.0/packages/tui/src/overlays/model-selector.ts).

`stop`, `cancel` (or `abort`, `nevermind`), `reset` and `chatid` alone in a
message work without the `!`. Only the turn's sender or the owner can stop
a turn; the owner's `stop` and `cancel` clear everyone's queued messages.
A turn's reply goes out at its native result. Pi/OMP, Claude and Codex keep
session processes warm for 15 idle minutes; AGY stays per-turn. `max_parallel`
counts running turns; above 1, one slot is reserved for the owner's live
turns. A caller who must wait for a slot is told once ("Queued — starting
when a slot frees. — heimdall"). Optional `harness` limits: `idle_timeout_seconds` (900),
`max_lifetime_seconds` (14400), `max_warm` (8 idle workers, LRU),
`run_timeout_seconds` (1200). Changed launch identity/settings, reset or
harness selection discards workers. `!status` shows warm harnesses and idle ages.
Stop uses native interrupt, discards the unclean session and sends one reply.
At shutdown all processes receive SIGTERM, then SIGKILL after 5 s if needed;
Heimdall waits for them. Local mode exits once turns and deliveries finish,
then shuts down idle workers. Native session-end hooks fire at worker exit;
per-turn hooks still fire per turn.

A conversation is a chat, or one thread in it: `!use` in a thread changes
neither the other threads nor the chat itself. Each verified caller has
their own native session per conversation. A message sent
while the sender's own turn runs steers it (messages that wait while
another is handed over go together, as one steer); everything else queues
as a follow-up. Replies end with `— <harness>`.

### Telegram Secretary Mode

When the owner connects the bot to his Telegram account (Business, chat
automation), Heimdall drafts replies to his contacts, and nothing is sent
without the owner's tap:

- A contact's messages are drafted once per burst, after 60 s of quiet,
  as an owner turn in the owner DM, thread `biz<chat>`. The contact's text
  and the recent chat history are untrusted context.
- Each draft is one card in the bot DM: contact name, incoming text,
  draft, and **Send**, **Edit**, **Regenerate**, **Skip**. Send posts the
  draft into the contact's chat as the owner. It needs the connection's
  reply right and is claimed first, so it never sends twice. A refused
  send stays retryable with its reason. A send whose result is unknown is
  never retried on its own; the card offers "Send again (may duplicate)".
- Reply to a card with new text to replace the draft. Reply with
  `!regen <instruction>` to redraft with an instruction. A reply to a
  card is never an ordinary turn.
- The owner writing in the chat himself marks the card stale and pauses
  drafting there for 30 min. A contact editing or deleting a message also
  marks its card stale. A newer draft supersedes the older card. Cards
  expire after 24 h.
- Everything the router sends for a `biz` thread lands on its card or is
  dropped: never a plain post, a reaction or a file.
- State (drafts, recent history, pauses, the connection) is
  `telegram-secretary.json` (mode 0600) next to the Telegram upload
  directory, so pending cards survive a restart.

## Scheduled jobs

With `"scheduler": {"enabled": true, "default_tz": "Europe/Kyiv"}` in the
config, Heimdall runs jobs as the person who created them, at every fire
with their current role (design: [docs/scheduler.md](docs/scheduler.md)).

```
!jobs [all|details]                   your jobs (owner: everyone's)
!job add <json>               create a job (active, or "paused":true)
!job edit <id> <json>         change fields from its next run
!job show|history <id>        schedule, next 3 runs, options; last runs
!job confirm|discard <id>     approve or cancel a pending request (or reply Yes / No; Details shows settings)
!job pause|resume|run|stop|rm <id>
!job renew <id> [30d]         extend its expiry
```

A job: `{"name":"standup","schedule":{"cron":["0 9 * * MON-FRI"]},"prompt":"…"}`;
also `{"every":"15m"}`, `{"every":"2w","at":"09:00"}`, `{"at":"2026-12-01T09:00"}`.
`"to"` is `here` (default), `tg:<chat>[/<topic>]`, `slack:<channel>[/<thread>]`
or, for owners, `agentnet:<address>`. `"kind":"notify"` sends a fixed `text`.
Options: `quiet` (answer `NO_UPDATE` sends nothing), `expect`
(`tools`/`files`/`prefix` checks), `grace`, `until`, `overlap`, `session`,
`requires`, `timeout`, and at creation `paused`. An owner's agent run cut off
by its `timeout` or a restart continues as the same run (see Reliability);
`rerun_on_timeout` is retired and ignored. See
[retry limits](docs/scheduler.md#38-retries-and-result-checks). Employees: at most every
hour, here or their private chat, 10 jobs. Asked in plain language, a harness proposes a
job, an edit, or removal (`{"remove":"<id>"}` in a `heimdall-job` block);
Heimdall shows a card and only the person confirms (an owner's new job or edit
from a live private-chat message applies at once; in a group the owner confirms
it too). With several cards waiting, a plain yes or no answers all of them,
one line each, and `Details` lists them; no ids to type. A trusted T3 session
with `trusted_t3.manage` also creates and edits the owner's jobs at once
([external origins](docs/external-origin.md)). Removal follows `!job rm`
authority and running-run behavior; discard leaves the job untouched.

**Watch jobs** run a script with no AI turn and speak only when it has
something to say. Recurring checks belong here, not in system timers. An
owner installs an executable in `scheduler.checkers_dir` (a root-owned
directory; see [deploy/contabo/INSTALL.md](deploy/contabo/INSTALL.md)) and
names it: `{"name":"Competitor deals","kind":"watch","check":{"checker":"competitor-deals"},"schedule":{"every":"15m"},"to":"slack:C…"}`.
The checker is looked up at every run, so a new one needs no restart. It runs
as `run_as.owner` with no arguments, no stdin and a minimal environment
(`HOME`, `USER`, `PATH`, `LANG`, `TZ`, the identity variables,
`MEMENTO_PROCESSING=1`), for at most `timeout` (default 60 s, 10 s to 10 min).
Exit 0 with no output: nothing is sent. Exit 0 with text: the text goes to the
target as plain text (first 3500 bytes, then a "cut" line). Anything else is a
failed run; after `pause_after` failures in a row the job pauses with one
notice, and the script's stderr appears only in private notices. A checker
that needs arguments or secrets is a small wrapper script in that directory.

Runs deliver to their target with no typing or progress, never capture
memory, and send failures as fixed notices. Operators:
`heimdall sched list|show <id>|health|export -config FILE`, and
`heimdall drain -config FILE` before a restart (exit 0 idle, 75 timeout).

## Try it locally

```sh
heimdall local -config my.json -as owner
```

Type one message per line. Prefix `@user` and `#chat/thread` to switch the
sender and conversation for that line (e.g. `@employee #team/7 hello`); any
sender not listed in `owners` is non-root only with explicit
`standalone_access: true` in a non-hub test config. The local interface trusts
whoever types, so list `local:...` owners only in test configs.

## Reliability

- Conversation key = interface + chat + thread; one turn at a time per key.
- Inbound and outbound queues are persisted in SQLite before acknowledging.
- An owner's live chat turn or scheduled agent run continues as the same
  turn after a restart, crash, time limit, engine failure or refusal: on
  the same engine (its session reopened when it holds this run's input,
  else fresh with a recovery note), or after a failure or refusal on the
  next engine in the harness order: a refused engine never again in the
  run, a failed one not again in this pass. When every engine failed the
  run waits (backoff, kept across a restart) and tries them again; when
  every engine refused it ends with that attempt's line. Stop, reset and a
  job pause are final; 5 cutoffs in a row without progress (a spent pass
  counts once) end it with one line.
- Any other turn interrupted by a restart is reported to its chat, never
  re-run.
- Fallback to the next harness only if the previous one failed before its
  turn started (employees: also once after a refusal or dropped connection).
- Native sessions are resumed only after a cleanly finished turn.
- Delivery is at-least-once: a crash right after a platform accepted a reply
  but before Heimdall recorded it can repeat that reply.
- Unreadable access files admit nobody; messages wait (the router retries
  every second, in order) instead of being dropped.
- A failed turn-end write is retried 5 times; if it never succeeds, restart
  recovery handles the turn (an owner run continues; otherwise the answer
  text is still sent once, without files).
- A crash in one chat is contained there: one notice, the turn is not
  re-run (an owner run continues instead, silently). An interface that fails in its first 30 s stops Heimdall; later
  failures restart only that interface (Telegram, Slack), backoff 2 s to
  5 min.

## License

Apache-2.0. The harness adapters are ported from AgentNet; see [NOTICE](NOTICE).

Accepted `commands.unmentioned` entries: `stop`, `cancel`, `reset`, `chatid`, `help`, `status`, `which`, `all`. Exact standalone controls accept bare/slash forms (including `/abort`, `/nevermind`); `help`/`status`/`which` use `/help`, `/status`, `/which`, `!help`, `!status`, `!which`. `use` and `next` require addressing unless `all` is selected.

Owner Slack review fixes (2026-11-01): callbacks bypass durable staging and relay
only after Socket Mode acknowledgement. Identity/API failures drop callback
input without stopping interfaces. Ordinary DM privacy follows the event surface;
extra live DM verification is confined to enabled owner Slack access/sign-in.
Claude requires 2.1.295+ for hook `onFailure: block`. Codex uses native offline
configuration inspection to disable existing Slack entries without changing
transport. Non-root Pi homes currently receive no native MCP pending the hub
scope-root follow-up in [HANDOFF](docs/HANDOFF.md).
