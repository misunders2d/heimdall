# AGENTS.md — working on Heimdall

Heimdall is a thin, reliable message router between chat interfaces
(Telegram, Slack, future UIs) and agent harnesses (OMP, Codex,
Claude, Pi, AGY). One static Go binary, one config file, optional systemd
unit. It is one of three independent universal-install modules: Heimdall
routes, AgentNet connects agents, Memento remembers. AgentNet stays
separate; memory belongs to each harness's native hooks.

**Goal:** replace the Pi hub integration (today's always-on assistant) as the
single interface for every agent installed on the server, so any compatible
harness provides the current assistant's functionality. Tools on those agents
are gated per user, so the core requirement is conveying the
interface-verified caller identity to each harness process reliably, in the
form those tools read, never only as prompt text.

**Goal confirmed by the owner, 2026-11-10:** Heimdall is the gateway.
Harnesses stay unconstrained except by their own tool guards and limits.
Switching harness or provider must not affect jobs, reminders, tasks or
memory. In his words: "heimdall is the gateway, but harnesses remain
unconstrained, only by their own internal tool guards, limitations etc. I am
free to switch to whatever harness/provider I want without having to worry
about anytihng else - jobs, reminders, memories etc continue as if never
happened."

Its whole job, per message:

1. receive it from an interface;
2. attach the interface-verified caller identity and ignore callers it
   cannot identify;
3. pick the harness (default order or a `!` override);
4. call that harness with the correct native session for this conversation;
5. pass messages that arrive mid-turn to the running turn as steer or
   follow-up, where the harness supports it;
6. deliver the reply to the same interface, chat and thread, reliably.

- **Product overview, configuration and local testing**: [README.md](README.md).
- **Design of record** is kept by the owner outside this repository; this
  file records the rules the code must keep.

## Product rules that code must keep

Owner, phase 2: Heimdall has no memory intake or capture; memory belongs
only to harness native hooks. No-memory turns retain `MEMENTO_PROCESSING=1`.
Slack tests use fakes only; live app is shared with the hub and must never
be connected without the orchestrator arranging a live window. Never touch
the `heimdall-live` unit.

- **Keep it thin.** No invented subsystems: no activity boards, registries,
  job trackers or delegation layers. Memory is Memento's job; agent-to-agent
  work and job tracking are AgentNet's job; business connectors and tool
  restrictions are selected by caller role. Owners retain native automatic
  modes. Employees use confined readers and explicit tool/MCP restrictions;
  unsupported or unvalidated launches are refused. No extra services.
  Exception: opt-in `owner_slack` exposes Slack MCP read/search only to owners
  in private Telegram chats or live-verified same-workspace Slack 1:1 DMs,
  on Pi/Claude/Codex; never ambient or scheduled turns. Other turns have
  Slack disabled. See [setup runbook](docs/owner-slack-read.md).
  Exception, durable tasks (owner, approved 2026-11-08/09): owner tasks are
  durable commitments on embedded DBOS Transact Go with its SQLite system
  database (`internal/durable`, `<data_dir>/durable.db`,
  [docs/durable.md](docs/durable.md)). The hub orchestrates all owner tasks:
  only Hub (root) is an orchestrator, and the orchestration stays on the
  Heimdall swarm. Owner, 2026-11-10: follow the "Pi Durable" path, a
  reliable, disruption- and restart-surviving system that continues
  interrupted tasks. Off by default in code. Production runs it with
  `supervisor_review` and `assistant_work` on and `t3_dispatch` off.
  Wake rules, caps, the one owner line and T3 intake (`deploy/t3-intake`):
  [docs/durable.md](docs/durable.md). Owner, 2026-11-20: T3 work an owner
  agent starts is tracked to completion, never lost. Opt-in
  `durable.t3_tracking` (off by default): a wake's native T3
  launch/delegate/send results (never model text; ids and statuses only)
  are the task's recorded children, shown in wakes and `!work show`, and a
  read-only watcher wakes the task once when a child's run ends (a child in
  a linked environment through short native `t3_thread_wait` turns); T3
  intakes follow later runs and children, an active one yields to a newer
  request with one line, and requests missed while Heimdall was down are
  reconciled at startup, only under the trusted T3 owner as bound now.
  Owner, 2026-12-10: notices of a task added anywhere but the owner's
  private chat (`!work add` or `task_add`, the `@bezos` tag included) go
  only to the owner's private chat, bound at admission, never to the chat
  it was added in and never with its owner tag (superseding PR #64 for task
  notices); without a private chat the task is refused visibly. A held
  Slack watch task alerts the owner there, at most one line per channel and
  UTC day.
- **Identity comes from the interface, never from text.** Callers never log
  in. Each interface supplies a platform-verified principal: the numeric
  Telegram user ID; for Slack the verified email, which is the Slack
  identity (a Slack user ID alone never counts).
  A Slack caller needs the Pi hub live check plus a workspace check
  (`internal/iface/slack`): users.info returned a live email, the user is
  not deleted and not a bot, and belongs to the bot's own workspace
  (auth.test team ID). Slack Connect guests from other workspaces, and
  emails remembered from earlier lookups, never count. Display names,
  usernames and message text are never identity. A caller the interface
  cannot identify is ignored and logged, fail closed. When the access files
  cannot be read nobody is admitted, and messages wait instead of being
  dropped (`core.ErrAccessUnavailable`): the router holds and retries every
  1 s in order, Telegram keeps its offset (backoff), Slack leaves the event
  pending within its retry window. The verified identity is carried on
  every message handed to a harness, and to the harness process in the
  hub's identity variables (`docs/hub-parity.md`), including scheduled jobs
  (later phase), which store their creator and run under that creator's
  role and mode evaluated at fire time.
- **External verified origins** (owner, 2026-11-09): Heimdall is not coupled
  to AgentNet but receives identity from it. Scheduler control may also bind a
  run that a configured trusted local launcher started, only through
  [docs/external-origin.md](docs/external-origin.md): Heimdall connects to the
  launcher's own socket, checks its kernel credentials and that the peer
  descends from its direct child, and asks live again before commit.
  The launcher-verified requester must map explicitly to a current owner.
  Environment variables are never identity. A verified external human owner
  may add, list and show durable tasks. That owner's verified agents may
  only add tasks. Slack task admission requires a live-verified OAuth actor.
  External human owner job creates and edits apply at once. Removal
  requires human confirmation.
- **Owner's page** (owner, 2026-12-23): opt-in `owner_page` takes a new
  request or the answer to one exact open question from the owner's private
  web page, only through [docs/owner-page.md](docs/owner-page.md):
  `tailscale serve` to a root-only socket, the peer proven to be tailscaled by
  the kernel, one login, one origin, never from the hub itself, ownership read
  live. It stands for the owner in their private Telegram chat, where a copy
  of every message appears. Never add another action to it.
- **Roles.**
  - *Owner (root)*: `ADMIN_USER_IDS` authority only. File admins are admitted employees.
    Config owners are only an explicit non-hub fallback.
  - *Employee (non-root)*: Slack only, admitted by Pi's existing user OR chat whitelist
    after blacklist denial. Unknown callers are ignored, metadata logged only.
    Employees run under a separate UID with confined skill readers, no owner
    MCP, no Memento and no server administration. Any of OMP, Codex, Claude,
    Pi and AGY may be listed in `employee_harnesses`, each only after
    [native validation](docs/employee-native-validation.md) passes.
  - The employee OS account is checked by uid: never root's or the
    owner's, at startup and on every turn.
  - When Heimdall cannot switch to a turn's OS user (it is not root and the
    user differs from its own), the turn is refused. An employee turn never
    runs as the owner.
  - Employee turns use Sergey's existing harness installs/logins. Employees
    never log in; no second login. Isolation is implementation work. Never
    copy credentials or expose owner homes. Keep employee turns disabled until
    native restrictions and signed Slack caller access to Mellanni are validated.
- **Modes.** Both corporate and personal modes keep Memento owner-only.
  Employee turns force `MEMENTO_PROCESSING=1`, remove memory MCP and disable
  native memory hooks. ACL-safe company knowledge belongs to Mellanni.
- **Prompt-injection scoring is log only** (owner, 2026-10-30;
  `internal/router/guard.go`). The hub's scoring of every admitted message
  (ambient ones included), on every interface, never blocks or alters a
  message. A message at the hub's block score (4) is logged as one JSON
  line: score, pattern names, interface, chat, thread, caller key and
  message ID, never the text, to `<data_dir>/prompt-guard.log`, rotated to
  one `.1` file at `prompt_guard.log_max_bytes` (default 1 MiB).
- **Sessions per verified caller.** Native sessions are kept per
  (conversation, verified caller, harness), as the Pi hub does. A harness
  process serves exactly one caller: a mid-turn message steers only the
  sender's own running turn, a turn batches only that caller's messages, and
  anyone else's message queues. Only the turn's caller or an owner can
  `!stop` it.
  Owner interactive turns may receive a pointer to the same caller's earlier
  native transcript when starting fresh or resuming behind another harness.
  No transcript is copied or summarized; reset removes these bindings.
  Exception: an owner run that continues on a fresh session after a cutoff
  (Durable owner runs) gets a recovery note with the previous engine's last
  words (at most 4000 characters), its undelivered answer (at most 2000)
  and the run's own input. Employees, scheduled jobs and MCP controls
  receive no pointer.
- **Conversations.** Key = interface + chat + thread. Same key: one turn at a
  time. Different keys run in parallel up to `max_parallel` running turns. Idle warm processes use no turn slot.
  With `max_parallel` > 1 one of those slots is reserved for the owner's live
  turns, which take it first (none at 1). A caller who must wait for a slot
  is told once: "Queued — starting when a slot frees. — heimdall".
- **Telegram** (as the hub's connector). A private chat is always handled.
  In a group, exact controls allowed by `commands.unmentioned` work without
  addressing. Other messages are handled only if they mention `@<bot username>`, replies to one of the bot's
  messages, or is a later part of an album whose first part did. Every other
  group message from a person is never run or answered; it is kept only as
  bounded, untrusted context for that conversation's later turns (the newest
  1000 kept, 40 shown, 4000 chars each and 16000 in all, scrubbed; files
  only by label). `/start` is `!help`. The text, else the caption. A
  forward's text is quoted untrusted context ("Telegram forwarded message"),
  never a command or the sender's own words. Files
  (the message's and the replied-to message's, at most 20 MB) are downloaded
  into Heimdall's 0700 upload directory and, at turn start, copied into a
  per-turn directory owned by the turn's OS user; pictures also go natively
  to harnesses that take images. Album parts are held 1.5 s and run as one
  message. Answers go as Telegram Markdown with a plain retry; a harness may
  end one (each answer of a steered turn counts) with
  `[react: <ref> <emoji>]` lines to react. A harness sends
  files by leaving them in its turn's `out/` directory; Heimdall checks and
  copies them itself (never a path the model names) and sends them after
  the answer. A checked `<file>.caption` sidecar (never sent or counted as
  a file; one without its file is ignored and logged) goes with its file as
  one message, rendered by Heimdall to entities (`||spoiler||` included);
  over 1024 characters after formatting, it follows the bare file as a
  normal message. A GIF goes as an animation. Before polling,
  `getMe` must report the configured `telegram.bot_username`; Heimdall never
  calls `deleteWebhook` or `setWebhook`. The token comes only from
  `HEIMDALL_TELEGRAM_TOKEN` and never appears in errors or logs.
  Owner, 2026-12-06: "revert/remove secretary mode." Only `message`
  updates are polled; business messages and connections are ignored.
  Rows older versions left in Telegram `biz` threads are settled at
  startup without running or sending, and never count as private ingress.
  Jobs created there are paused at startup (their runs cancelled) and
  refused before every dispatch and turn start, whatever their target.
- **Shared addressing** (owner, phase 2): one config list,
  `commands.unmentioned`, controls Slack channels/threads and Telegram groups.
  Default `["stop","cancel"]`: exact standalone `stop`, `cancel`, `/stop`,
  `/stop@<bot>`, `/cancel`, `abort`, `nevermind` need no mention. Everything
  else needs addressing. `["all"]` permits every recognized command without
  a mention; `[]` requires addressing for every command. Private chats/DMs
  never require a mention. Stop affects only the requester's turn (or the
  owner's target); cancel preserves current behavior: callers may clear their
  own queued work while someone else runs, never that other turn or queue.
- **Slack**: Socket Mode only; `auth.test` must match `slack.team_id` before
  connecting. Tokens only from `HEIMDALL_SLACK_BOT_TOKEN` and
  `HEIMDALL_SLACK_APP_TOKEN`. One data-directory lock; no live connection
  during development. Every reply uses the root thread, DMs included
  (except private notices and failover copies, at the DM's top level). A
  shared message needs a bot mention unless the shared command policy
  admits it; replying in a bot thread alone does not count. Persist the raw
  event before ack; verify callers and fetch history/files after ack. Only
  verified same-workspace humans enter the router. Message subtypes are
  allowlisted. Live history, stored ambient and recent assistant deliveries
  share one bounded untrusted context budget. Thread history uses cursor paging
  (at most 25 pages of 200), retaining the newest 40 messages before the
  inbound timestamp; incomplete paging reports live history unavailable.
  Inbound files default to
  200000000 bytes each (`slack.max_file_bytes`), reserving 1 GiB free disk
  space across concurrent downloads; bearer tokens go only to allowlisted
  Slack file hosts. Progress includes hub-filtered public thinking summaries
  (NFKC, privacy filters and display budgets), tools and phases via optional
  native telemetry. Final replies are fresh, escaped, chunked thread messages;
  outbound row IDs reconcile ambiguous sends. Delivery remains at-least-once.
  Status is deleted after confirmed text/reaction delivery, compacted if
  deletion fails, and recovered after restart. Files out use checked outboxes
  and the supported external-upload flow, a `.caption` sidecar as the
  initial comment; reactions use Slack names.
- **Slack watches** (opt-in): `heimdall slack-watch` changes durable channel,
  thread or DM rules on the running service. An owner sponsors the run and the
  verified requester stays recorded. Work uses the owner's normal tools and
  follows the rule as task instructions. Answer-only follows normal harness
  selection and asks for general knowledge, native read-only Memento and
  Mellanni MCP. The harness can delegate reads through its native tools.
  Tool permissions stay with the harnesses and connectors. New launches and
  unsent replies are fenced by the watch revision.
  Relevant results are attributed as AI coverage and go to the original
  thread. Owner, MEL-890 (2026-12-03): in shared conversations (channels,
  group DMs) an answer watch admits only a newest post that addresses the
  owner directly by Slack mention or first name, never by quoted or
  forwarded text or a passing reference; verified 1:1 DMs keep full
  coverage. A shared work watch still does untagged work its rule allows but
  answers on the owner's behalf only an addressed post. Setup is in
  [README.md](README.md#slack-watches).
- **Harness choice.** Default order `codex → claude → pi`
  (configurable). Fall back to the next harness only when the previous one
  failed before its turn started (before any side effect is possible).
  Exception (owner, 2026-12-01: never make him switch engines or paste
  commands): an employee's live chat turn moves once to the next of their
  `employee_harnesses` in order when Claude's native safety check refused
  a step, or when the provider connection dropped before any native tool
  started. The caller gets one line ("Claude was blocked; finishing with
  <engine>"), the first engine's answer is dropped and the next engine is
  told why (tool name only). Not after accepted steers, and never for
  scheduled or review turns. An employee's explicit choice (`!use
  <harness>`, `!<harness> <msg>`) never falls back; a refusal there gets
  one plain line saying what blocked it. Owner runs continue instead
  (Durable owner runs); a pin only picks their first engine.
  Harness replies carry no signature (owner, 2026-11-03); `!which` names the
  conversation's harness and its configured thinking level (read from the
  harness's own config; agents change it themselves), the running turn's,
  and the last reply's when it differs. Heimdall's own notices end `— heimdall`.
- **Steer and follow-up.** Mid-turn messages steer by default; `!next`
  queues instead. Steers that wait while another is handed over go to the
  harness together, as one steer framed in order with all their images (at
  most 10 natively, every file by path). A steer counts only on the
  harness's own acknowledgement; when acceptance is unknown the sender is
  told and nothing is replayed.
  The reply keeps what the harness answered to every input it took (the
  prompt, then each accepted steer), never only the last answer. A turn
  ends, and its reply goes out, at the native result event. Pi/OMP, Claude,
  Codex and AGY (`agy acp`) retain a process per conversation + verified
  caller + harness.
  Launch fingerprints cover caller/role/private/Slack scope, OS credentials,
  environment, executable/directory/home and native settings. Changed launch,
  reset or harness selection discards the worker. Config reload is restart.
  `harness.idle_timeout_seconds` defaults to 900, `max_lifetime_seconds`
  to 14400, `max_warm` to 8 (idle LRU), `run_timeout_seconds` to 1200;
  `max_warm_per_harness` caps one harness's idle workers inside that
  (default `{"agy": 2}`, merged with config; 0 keeps none); like idle
  expiry, it never evicts a worker with pending native background work.
  Idle workers hold no `max_parallel` slot; native results release slots.
  Stop sends native interrupt (Pi/OMP abort, Claude control request, Codex
  turn/interrupt, AGY `session/cancel` past the start fence, one-shot and
  cap-zero runs too), then discards the unclean process/session with bounded
  SIGTERM/SIGKILL fallback. Exactly one stop command reply; no duplicate
  cancelled-turn final. All workers are terminated and waited for at shutdown.
  Per-turn hooks remain native; session-end hooks move to worker exit.
- **Reliability.** Inbound and outbound queues are persisted (SQLite) before
  an interface acknowledges a message upstream. An employee's turn, a
  review or native background work interrupted by a restart is reported to
  its chat and never re-run; an owner run continues (Durable owner runs),
  and background work of that same request is ended silently and named to
  the continuing engine instead (stored with the run, so a second restart
  keeps it). A turn stopped or reset before the restart
  just ends, unreported (the stop already answered). Messages that never
  started run after the restart. A native session is resumed only when its
  last turn finished cleanly (AgentNet's rule), native tasks that settled
  done included, except that a durable owner run's next attempt reopens the
  cut-off attempt's own session when its native record allows; otherwise a
  fresh session starts, noted in the service log only (owner, 2026-11-10:
  no engine/session notes in chat). Outbound delivery is at-least-once: a crash
  between a successful platform send and its local acknowledgement can repeat
  that one message. Say so; never claim exactly-once.
  An owner's reply, its files and durable task notices (scheduled owner
  runs included) whose delivery failed for good are copied, with a note, to
  the owner's private Slack DM, then Telegram, each at most once; the
  failure and its copy are one transaction and the receipt follows the copy
  (owner, 2026-12-10). Employee and Slack watch replies never are.
  A failed turn-end write is retried 5 times (backoff from 250 ms); if it
  never succeeds the turn is left for restart recovery and, except for an
  owner run (which recovery continues), the answer text is sent once
  directly (no files); its "sent" record is retried until it succeeds. A
  crash (panic) is contained to its chat: one notice, the turn is not
  re-run; an owner run instead continues, silently, and the panic counts
  as a cutoff without progress. An interface failing within 30 s of its first start stops
  Heimdall; a later failure restarts only that interface, backoff 2 s to
  5 min (Telegram and Slack are restartable).
- **Durable owner runs** (owner, durable PR1 brief: "ANY harness should be able
  to pick up and continue. and should be aware of all running jobs." and
  "it must not block anything for me"). An owner's live chat turn and an
  owner's scheduled agent run (not watch checks, reviews or MCP controls)
  continue as the same turn when an attempt is cut off: a restart or crash,
  its time limit, an engine failure or a step its safety check refused, a
  recovered panic. An engine whose native record Heimdall cannot read (AGY)
  is never continued once it took the request (or after a restart cut it):
  the run ends as that attempt did, noting it was not continued, for the
  person to check what it did. The next attempt runs on the same engine (the first, a
  pin included, is stored with the turn) and reopens its session when the
  native record holds this run's input (a user message since the run
  began; a reused session's older history does not count). A refused
  engine is excluded for the whole run; an engine that failed, before or
  after its turn started, for the current pass. The run moves to the next
  engine in the live `harness_order` (wrapping) left in the pass, the
  no-progress count unchanged unless there was progress. When every engine
  not refused failed, the pass is spent: counted once, the failures are
  cleared and the next pass starts after the backoff (10 s doubling, at
  most 5 min), stored with the attempt so a restart keeps that time and is
  not counted. When every engine refused, the run ends at once as that
  attempt did, with its one line. A fresh session gets the recovery note, the calls in doubt
  ("interrupted, outcome unknown: check the real effect before
  repeating"), the exact request of an interrupted scheduler call or of
  one that returned an error (its outcome unknown; repeated with its
  `request_id` it returns the saved result), replies
  already delivered and the run's stored messages: the original input and
  accepted steers, with their files. The continuing engine decides;
  nothing is held. Never continued: a stop or reset (committed before the stop; a stop
  that cannot be recorded is refused), job stop, removal or pause, an
  approval or sign-in only the person can give, a conversation too long to
  send again, an admission, identity or OS-account refusal. One fence: once
  any of those is committed no attempt launches, checked in the
  transaction where an attempt binds its engine, before any input, with a
  scheduled run's job state (a pause committed before the turn existed
  counts; a paused job's manual run may launch); a pause lets a launched
  attempt finish. A run that gave up loses to a fence committed before its
  end is written. A fenced job run ends cancelled, without a notice, in
  process and after a restart. Heimdall's turn, message, session and reply
  writes carry the attempt; native background events do not. Cutoffs
  without durable progress (no tool call completed without an error) are
  counted (a restart, time limit or panic each, a spent pass once), a
  clean shutdown not; at 5 in a row the run gives up with its one line
  ("⚠ Stopped after N tries without progress; nothing more will run for
  this request."). There is no other ceiling. Codex tool errors are read
  from result text (its rollout has no per-call status), so a missed one
  only counts as progress. Every owner turn is told of the job runs
  running or waiting to start: by name in the owner's private chat and in
  scheduled runs, as counts in shared chats; the private chat also gets
  the owner's task count and issue ids, pointing at `task_list` /
  `!work list` for details. The note is turn context, capped at 400
  characters.
- **Prompt, Instructions, Context** (owner, 2026-12-06: "cache miss is
  unacceptable"; owner, 2026-12-07: no unapproved prompt bloat). The native
  prompt is the person's own text. Static rules (interface, files, reactions,
  jobs/tasks, Slack watches) are session Instructions, byte-identical every
  turn of a conversation and caller (`--append-system-prompt` for
  Pi/OMP/Claude, `developerInstructions` for Codex), at most 2,176 bytes.
  Per-turn facts (frame, files, continuation) are turn Context,
  request-local, never persisted to the native transcript; ordinary trusted
  Context at most 1 KiB. Adding any new always-on text to `Instructions` or
  `Context`, or raising `maxInstructions`, `maxTurnContext`, or `ifaceRules`,
  requires Sergey's explicit OK; manuals and procedures belong in shared skills
  (`agent-skills`). Nothing ever edits the system prompt or earlier messages
  (`cache_guard_test.go`, `deploy/contabo/engine-check.sh` cache gate).
  Owner policy (`policy_file`, his `APPEND_SYSTEM.md`, at most 3,500 bytes,
  fail-closed in check-config, run and local; drain and sched never read
  it) is `Spec.Policy`, separate from `Spec.Instructions`: one
  string `Policy + "\n\n" + Instructions` in the single
  `--append-system-prompt`/`developerInstructions` of Pi, OMP, Claude, Codex
  (employee Claude always has shared `AGENTS.md` first); never AGY. Claude uses
  `--system-prompt-snapshot off --exclude-dynamic-system-prompt-sections`;
  a Codex thread with another policy hash (or none) starts fresh.
- **Commands** use the `!` prefix on every interface (Slack forbids `/` in
  threads): `!help`, `!status`, `!which`, `!stop`, `!cancel`, `!reset`, `!chatid`,
  `!use <harness>` (owner only; sticky per conversation: chat + thread), `!use default`,
  `!jobs`, `!job …` (scheduler),
  `!<harness> <msg>` (that message only), `!next <msg>`. The hub's control
  words work alone in a message without the `!`: `stop`, `cancel`
  (`abort`, `nevermind`), `reset`, `chatid`. Stop is limited to the turn's
  caller or an owner; cancel clears only the caller's queued work (the owner
  may clear everyone's). `reset` forgets only
  the caller's own sessions in that conversation.
  Unknown `!word` commands are answered with help, never sent to a harness.

- **Scheduler** (phase 3a; design of record [docs/scheduler.md](docs/scheduler.md)).
  - Jobs run as their creator; role and admission are evaluated at every
    fire, where the run's turn starts. Slack creators are re-verified live.
    Never another identity.
  - One run per job and slot: `UNIQUE(job_id, slot)` in the same
    transaction that creates the run. Delivery is at-least-once.
  - Scheduled turns: their own conversation `sched:<job_id>`, delivering to
    the captured target; `Private=false`; no `owner_slack`;
    `MEMENTO_PROCESSING=1` (never automatic capture); owner-approved read-only
    workflows may deliberately recall native Memento memory and use existing
    authorized connector tools. The selected agent owns tools and delegation;
    the scheduler adds no special harness profile.
    Shared native policy hooks remain enabled; `owner_slack` stays live-only.
    A fresh session by
    default; no progress messages; never a warm worker.
  - Retry only before the ready signal. An owner's agent run that is cut off
    continues as the same run (Durable owner runs); other interrupted runs
    are never re-run, except `idempotent` jobs (once). `rerun_on_timeout`
    is retired: old definitions parse and the field is ignored.
  - Models propose jobs only when asked, through the answer block. Direct owner
    person turns apply new jobs and edits with the reply in one transaction,
    without a card, only in a private chat from a live owner message; in a
    group the owner confirms it. Non-owners and removals still
    require a human confirmation in
    the same conversation within 24 h (`!job confirm`, or a bare yes/no that
    Heimdall matches itself, ignoring surrounding whitespace and trailing
    punctuation, whole replies only). The same caller and conversation are
    required for word replies; with several of that caller's drafts waiting
    there, one yes/no answers all of them, one line each, and Details lists
    them (owner, 2026-11-11: no typing ids). Cards use native
    Slack/Telegram Markdown, a short purpose, exact human-readable schedule,
    destination, truthful state/effects and Yes/No actions. Raw IDs, cron,
    harness fields and prompts stay in opt-in Details/operator views; private
    prompt visibility remains caller-scoped. Paused cards never imply an active
    next run. Shared-chat privacy stays unchanged. Blocks from
    scheduled turns are ignored; MCP controls from Heimdall turns never
    auto-apply. Trusted T3 with `trusted_t3.manage` (owner, 2026-11-11: "T3
    is a trusted source of scheduling") creates and edits the bound owner's
    jobs at once, like an external owner origin; removal, checkpoint and
    acknowledge stay refused.
  - Notices are fixed templates ending `— heimdall`; no model text in
    shared channels.
  - AgentNet: owner jobs may name an address; the agent delivers; Heimdall
    never talks to AgentNet.
  - Recurring checks belong in Heimdall jobs, not system timers (owner,
    2026-11-10: Heimdall handles all reminders and recurring tasks).
  - Watch jobs (3b, checker part): an owner job names a checker, a file in
    `scheduler.checkers_dir` resolved at every run (root-owned directory,
    not group/world-writable; no arguments or paths in the job). It runs as
    `run_as.owner` with a minimal rebuilt environment, no AI turn, its own
    cap of 2 outside `max_concurrent`/`per_creator`; empty output is quiet,
    text is delivered plain (cut at 3500 bytes), failures speak only at
    `pause_after`, stderr only privately. No `until` required. Event watches,
    cursors and prompt mode are not built. One Slack consumer and one
    Telegram poller.
  - `PI_SCHEDULER_TOOLS=0` on Pi and OMP turns while the scheduler is
    enabled. Production restarts run `heimdall drain` first; its hold
    applies where a run's turn starts.
  - A job command's change is stored with its answer, in one transaction.

## Harness adapters

`internal/harness` ports AgentNet's proven adapters (`internal/client`:
`pirpc.go`, `claudestream.go`, the Codex app-server bridge in
`codexroom.go`, `agyacp.go`, `harnesslaunch.go`, `proc_unix.go`). Port
behaviour; do not reinvent. When a harness protocol changes, compare with
AgentNet's current adapter first and record the source revision in the file
header. Left out on purpose: AgentNet's room tool, approval relay UI,
thinking stream and live-session reply registration.

- Anything the native automatic mode still escalates (an approval or input
  request) ends the turn as *needs human*. Exception: Pi native MCP sign-in
  UI is relayed for owners in private chats; the same verified caller
  supplies the callback. Employees never sign in. Each employee turn receives
  a signed Slack caller token for Mellanni ([employee engines](docs/employee-engines.md)). Callback URLs/codes are ephemeral and never
  persisted, logged, echoed, or included in model context. Slack callback
  controls bypass raw-event staging; ordinary events retain persist-before-ack.
- Sessions: Pi and OMP use a per-session `--session-dir` with `--continue`
  (verified: an empty directory starts fresh, the same directory resumes);
  Claude `--session-id` / `--resume`; Codex app-server `thread/start` /
  `thread/resume`; AGY ACP `session/new` / `session/resume` (`session/load`
  fallback, its replay not read). AGY's session rules go in
  `_meta.antigravity.systemPrompt.append` at every cold `session/new` or
  `session/resume` (a resume's append replaces the old, checked on 1.5.27).
  Owner AGY loads policy itself from its `GEMINI.md`, so an owner append
  carries only the conversation's instructions, never the policy. Employee
  AGY has no `GEMINI.md`: its append carries the shared `AGENTS.md`, the
  policy and the conversation's instructions. Owner AGY launches add
  `--dangerously-skip-permissions` (`agy acp` ignores `--mode`); employee
  AGY never gets it, runs inside a disposable access-only lease
  (`--gemini-dir`, `--agent heimdall-employee`, `--sandbox`, `PreToolUse`
  guard; its controls root-owned and immutable to the employee) under a
  Linux Landlock ruleset (`heimdall hook agy-sandbox`, fail-closed) with
  approved business MCP servers in-band and never resumes
  (`conversations/` dies with the lease). An ACP permission request is
  answered with its one unique `reject_once` (a malformed, duplicated or
  ambiguous request `cancelled`) — except an employee turn's unambiguous
  `call_mcp_tool` on an approved business server, which is allowed once —
  and any other client request `-32601`; rejections end the turn *needs
  human*.
- Steering: Pi/OMP RPC `steer`, Claude stream-json user input confirmed by
  its replay, Codex `turn/steer`, AGY a second `session/prompt`: agy ends
  the earlier prompt with a bare `end_turn` (the handover, accepted) and
  the turn with the steered answer (only a bare `end_turn`: a bare
  `cancelled`, `refusal` or `max_tokens` ends the request); a prompt agy
  answered with usage before reading the steer leaves it unknown,
  `session/cancel` is requested (unconfirmed) and the session is not
  resumed. Text before an AGY tool call is never the answer. OMP answers
  the prompt and each steer with separate final texts; all are kept. A
  Claude steer written while Claude produced its result runs as Claude's
  next turn in the stream: no more input is sent and that turn is waited
  for. A stop meanwhile stops the turn (never an answer, session not
  resumed); if that late turn fails, exits non-zero or without its
  result, or asks for approval, the answers already given stand with a
  note and the session is not resumed. Codex folds a steer taken while it works into one final
  answer; a steer it accepts after a final answer, before the turn
  completed, gets a final answer of its own (both checked live, 0.166.0),
  and both are kept. A steer Codex acknowledges only after the turn
  completed counts as unknown: the sender is told, nothing is replayed.
- Unused or undecodable native protocol lines are skipped with metadata-only
  diagnostics (length, allowlisted event type, error kind). Claude optional
  system message fields do not invalidate answers. Native results remain
  required; replay, subagent and session-switch checks remain enforced.
- Heimdall keeps its own adapters. T3 Code is for coding only, never a
  route for chat turns (owner, 2026-10-30).
- The turn's ready signal is the side-effect boundary used for fallback. A
  harness that answers, or asks for an approval, before that signal has
  taken the turn too: no fallback. The only later fallback is the
  refusal / dropped-connection exception under Harness choice.

## Code layout

| Path | What |
|---|---|
| `cmd/heimdall` | CLI: `run`, `local`, `harnesses`, `check-config`, `sched`, `drain`, `version` |
| `internal/core` | principals, roles, modes, conversation keys, messages |
| `internal/config` | the one JSON config file |
| `internal/store` | SQLite: inbound/outbound queues, turns, sessions, chat settings, jobs and runs |
| `internal/schedule` | cron, interval and one-off slots in a zone, the DST rule |
| `internal/scheduler` | due loop, job rules, commands, drafts, outcomes, notices, `sched`/`drain` |
| `internal/durable` | durable owner tasks on DBOS + SQLite (`durable.db`): admission, review, assistant work, dispatch |
| `internal/harness` | ported native adapters, launch as an OS user |
| `internal/router` | conversations, `!` commands, steer/follow-up, fallback, delivery |
| `internal/iface/local` | local stdin/stdout interface for end-to-end tests |
| `internal/iface/telegram` | Telegram Bot API long-poll interface (`heimdall run`) |
| `internal/iface/slack` | Socket Mode, live identity, context, progress, delivery and files |
| `docs/` | `HANDOFF.md` (state and next steps), `hub-parity.md` (hub variables) |

## Working rules

- Development/testing normally runs on a laptop. Explicit owner authorization
  permits isolated work-clone coding/fake tests on the hub, never live runtime.
- Secrets come from the environment (Infisical in production) or owner-only
  files; never commit, log or print them. Harness environments never inherit
  Heimdall's own `HEIMDALL_*` variables (tokens, Google client); Heimdall
  supplies the turn directory and caller capabilities. The Mellanni caller
  signing key stays in the service environment.
- Never commit private deployment details (user IDs, emails, hostnames,
  server paths or specs). Example configs use placeholders. Private context
  documents stay outside the repository.
- Logs carry metadata only (conversation, turn, harness, state), never
  message text or native output.
- Keep it lean: standard library, pure-Go SQLite, pinned coder/websocket
  and owner-approved x/text for NFKC (static binary,
  `CGO_ENABLED=0`). Add a dependency only when a requirement needs it.
  Direct dependencies today (`go.mod`): `modernc.org/sqlite`,
  `coder/websocket`, `golang.org/x/text`, `golang.org/x/sys` (Linux peer
  credentials), `adhocore/gronx` (cron) and DBOS Transact Go v1.8.0 (durable
  tasks, owner-approved 2026-11-08/09; it brings its own indirect modules).
- CI (`.github/workflows/ci.yml`) runs vet, race tests and the static build
  on every push and pull request; the repository is public, so CI uses no
  secrets. Owner, 2026-11-10: only the main branch may run in production; before
  a release, run `deploy/contabo/engine-check.sh` against the real engines
  (release steps: [INSTALL.md](deploy/contabo/INSTALL.md)).
- Tests: `go vet ./...` and `go test -race ./...` (fake harnesses speak each
  real protocol). Live harness checks are manual: `heimdall local` (or
  `heimdall run` with a separate test bot's token, never the production
  bot's) with a scratch config and data dir outside the repo, synthetic
  prompts, and `MEMENTO_PROCESSING=1` in the environment so test turns are
  not captured as memory. Remove the scratch state afterwards.
- Commit and push regularly; leave the tree clean. Credit participating
  coding agents in commit trailers.
- Claims must match evidence: a fake-harness test is not a live harness run.

## Scope and phases

1. **Now (framework):** core router, identity and modes, persisted queues,
   session store, harness selection and `!` commands, steer/follow-up,
   delivery, ported adapters, local CLI interface, and the Telegram
   interface (end to end on the development machine).
2. Slack interface. AgentNet stays separate and is never a Heimdall interface.
3. Scheduler (jobs carry and run as their creator): 3a built (jobs,
   drafts, Pi tool switch); 3b checker watch jobs built; event watches,
   cursors and prompt mode not built.
4. Production cutover (done: production runs Heimdall).
