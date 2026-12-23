# Durable commitments (MEL-763, slice 1: partial)

Status (2026-11-10): **off by default in code** (`durable.enabled`).
Production runs it enabled, with `supervisor_review` and `assistant_work` on
and `t3_dispatch` off. The owner approved durable tasks on DBOS + SQLite on
2026-11-08/09, and on 2026-11-10 set the direction: the "Pi Durable" path, a
reliable, disruption- and restart-surviving system that continues
interrupted tasks. The hub (root) is the only orchestrator of owner tasks.
This file records no live verification of the items under "Not qualified". Slice 1
is **partial**:
- worker results are observed without the owner (T3 observer);
- with `supervisor_review`, the verdict comes from a server-initiated
  review turn of the creator's harness (see Verdict);
- with `t3_dispatch`, each attempt is sent by a turn of the creator's
  harness with its native T3 tools, bound by the engine's own tool result
  (see "Dispatch").

This is not complete MEL-763. See "Not qualified" below.

Owner live chat turns have a separate Heimdall startup recovery path
([MEL-801](between-turn-delivery.md#owner-chat-recovery-after-restart-mel-801)).
DBOS remains responsible for commitment wakes, including interrupted
`!work` turns. A wake never enters chat recovery.

## What it is

Heimdall embeds [DBOS Transact Go](https://github.com/dbos-inc/dbos-transact-golang)
v1.8.0 (MIT), using its SQLite system database. DBOS owns:
- persistence and crash recovery;
- durable waits and timers (`Recv`, `Sleep`);
- admission queues;
- per-step retries.

Heimdall adds thin adapters only (`internal/durable`).

Each commitment is one DBOS workflow, and its workflow ID is the Linear
issue identifier. **Linear stays canonical.** `!work` is the execution view
linked to it.

Steps, each checkpointed:
1. **Admission.** The commitment is committed to `<data_dir>/durable.db`
   (WAL, `synchronous(FULL)`) before `!work add` answers. The commitment
   workflow itself is not queued (see Capacity). A repeated issue returns the
   existing commitment.
2. **Dispatch.** Runs only with `t3_dispatch` (a `Dispatcher`), as a child
   workflow on the resource queue (the only queued part). Without it the
   owner-selected harness dispatches natively. See "Dispatch". A held
   dispatch is never replayed; `!work retry` dispatches under a new key.
3. **Wait** for a report on the current attempt. With `t3_command`
   configured, a `worker=t3:<thread>` is observed read-only
   (`thread show --json`), backing off from 30 s to 10 min.
   - Chronology is the host's run order (`runCount`), never thread
     metadata such as `updatedAt` (a rename or organize changes it). A run
     counts only if it started after the attempt's floor, read once *before*
     dispatch (so a run that completes before the first post-dispatch read
     still counts), else the last read of an earlier attempt. It becomes the
     report, attributed to the observer, still unaccepted.
   - A dispatched attempt is bound tighter: only the run named by its
     dispatch receipt reports, with that run's own reply. A later run of
     the same thread (its latest) is never attributed; if the worker is
     idle and the receipt's run has no reply in its latest messages, that
     is a visible unresolved note.
   - With no such read (the very first read of attempt 1 failed), the first
     healthy read sets the floor; the run it shows stays **unresolved**
     (visible note), never reported, until a newer run finishes.
   - Runs already used as evidence never count again.
   - A worker question shows as `worker_waiting`, with one notice.
   - An unreachable observer is a visible note, never terminal.

   Owner `!work report` remains as a fallback. Silence is never terminal.
   After `silence_seconds` (default 86400; a negative value disables
   notices), there is one notice per attempt and phase, then a quiet
   durable wait. `!work` shows how long it has been.
4. **Evidence precheck.** Deterministic, and it can only *reject*:
   - empty evidence fails;
   - a `gate=git:/repo` needs a full commit SHA that exists in that repo.

   A rejection opens the next attempt. With a dispatcher, that attempt is
   dispatched with bounded repair feedback (the rejection reason, at most
   1000 bytes) inside the admitted brief, which it may not widen.
5. **Verdict.** Without `supervisor_review`, the report is delivered as an
   **UNACCEPTED worker report**, and only a verified live owner's
   `!work accept` accepts it. With `supervisor_review`, nothing is sent
   before acceptance: the report, the review and its rejections stay in
   execution state (`!work show`). A reject opens the next attempt. See
   "Supervisor review".
6. **Deliver** the accepted result to the original route, or to the owner's
   private chat for a task added anywhere else (see "Where notices go").
7. **Next authorized action.** If declared at admission (`| next: …`):
   with a dispatcher, it is dispatched once, as the next attempt, after the
   first stage is accepted; once that is accepted the commitment retires.
   Nothing else is chained. Without a dispatcher, the commitment stays
   **open** after acceptance, an owned visible dependency, until the owner
   closes it. With no next action it retires.

Every delivery uses the existing outbox under a structured effect key
(`ISSUE/effect/attempt`). The key is kept in outbound `extra`, which needs
no schema version change, so an older Heimdall still opens the database. A
repeated key returns the first reply. A key bound to another route is an
error. The workflow waits for the reply's receipt:
- **Transient failures** follow the outbox's existing retry policy.
- **A permanent failure is never replayed.** A notice then fails over to
  the owner's private chats (below); its receipt is the copy's. When that
  fails too, the commitment shows `held` with the failed receipt until
  `!work retry` or `!work close`. Events that arrive meanwhile are kept. A
  key bound to another route is held the same way.
- **Technical errors** (database, observer) retry with a durable backoff
  from 10 min to 1 h, shown as a note ("technical retry of …"). Native
  denials and route conflicts are `Permanent`: held, not retried.
- **A reply in flight when Heimdall died** is not enqueued again. The
  outbox's restart policy decides (sending becomes pending, at least once).

Events such as report, accept, reject, retry and close carry the attempt
they belong to. Stale attempts are ignored. The DBOS idempotency key is the
source message identity, so a redelivered message counts once.

### Where notices go

Owner, 2026-12-10: a task added anywhere but the owner's private chat
(`!work add` or `task_add` in a channel or group, or through the owner's
`@bezos` tag in a colleague's DM) sends every notice to the **owner's
private chat** (`Commitment.Notify`, bound at admission from their latest
verified private chat, on Slack its top level; one of another Slack account
than the caller's, or of an unknown one, does not count). Never to the chat it was
added in: no reply target, no thread and no `slack_owner_tag` go along.
This supersedes the task-notice part of PR #64; the turn that added the task
still answers where it was asked. With no private chat the task is refused
with a line saying so. `Commitment.Route` stays the chat it was added in,
for authority, visibility and turns. Slack watch work still answers in its
own thread. Commitments admitted earlier have no `Notify` and keep their
route.

### Delivery failover

Outbox level, no DBOS step, for durable notices (Slack watch replies
excepted), an owner turn's reply and its files, scheduled owner runs
included. When such a reply fails for good (a permanent platform error, or
its attempts used up), one SQLite transaction marks it failed with its
error, stores a private copy, and links the two. The copy names the failed
destination and the error. It goes to the owner's private Slack DM, or, if
that is where it failed, their private Telegram chat; each chat is tried at
most once, so it always ends. Whose chats those are comes from the owner's
own verified private messages (email and Slack member ID) against the access
files as they are now. The reply's row keeps its Slack owner's member ID and
workspace: the same email on another member is another person. An email seen
on more than one member links nobody to another platform; only a member ID
listed in `identities.json` does. `OutboundReceipt` follows the links: sent when
a copy is delivered, failed only when the last one failed; a malformed link
is a failure too. An attached file is kept until then, start-up pruning
included. Delivery is at least once, the copy included.

Every row Heimdall addresses to the owner's private chat itself (task
notices, hold alerts, copies; `private_to` in `extra`) is checked right
before it is sent to Slack: the owner's email is still a live member of the
bot's workspace and an owner, and the chat is the bot's DM with that member.
If not, it fails for good and goes on to the next chat; a check that cannot
be made, a Slack refusal such as `missing_scope` included, is retried.

A Slack upload of such a reply's file that fails posts no warning in the
chat: the file is copied instead, at once unless Slack was unreachable before
anything could be posted (then it is retried first). When no copy could be
delivered, one line says so in the chat tried last, stored with the failure.

Never: employee replies, Slack watch replies, a revoked watch, a post the
owner already answered, or a message that is only reactions. The marker and
link are in outbound `extra`; there is no schema change.

### Held Slack watch tasks

A watch task's lines never go to its thread, so a hold used to be silent.
One that is held (an approval request, repeated failures, a reply that
could not be delivered; not an owner's stop) now alerts the owner in their
private chat: at most one line per channel and UTC day, whatever the number
of tasks, retries and restarts. The alert's effect key
(`slack-hold/<owner>/<channel>/<date>`) is the limit. Only tasks admitted with
`Commitment.HoldAlert` do; earlier ones keep their recorded steps.

**Not exactly once.** Steps run at least once. Effects are reconciled by key
before any repeat. Platform delivery is at least once.

## Commands (live owner messages only)

```
!work [list] | !work show ISSUE | !work help
!work add ISSUE [worker=REF] [resource=NAME] [gate=git:/repo]... title [| next: …]
!work report ISSUE evidence… | !work accept ISSUE | !work reject ISSUE reason…
!work retry ISSUE [text for the next wake] | !work pause ISSUE | !work resume ISSUE | !work close ISSUE [note]
```

The caller is the router's verified ingress caller, the same one `!job`
uses. Employees and scheduled-run origins are refused. The creator, the
reply route and privacy come from the stored message and never from command
text. Visibility follows `!job`:
- in the verified owner's private chat, the owner sees their own
  commitments from every route;
- in a shared chat, only commitments created in that chat are visible;
  others answer "not tracked here" or "already tracked elsewhere";
- only a commitment's creator changes it.

`!work pause` is the explicit owner pause. It cancels the workflow with a
`paused_by` attribute. It never expires, and restart recovery does not
resume it. `!work resume` resumes it. Ordinary queueing and failures are
never shown as a pause.

## Supervisor review (`supervisor_review`)

A reported attempt is reviewed by one turn of the creator's harness choice
(the route's sticky harness, else the default order), run by the existing
router turn machinery. It is not a scheduler job and not owner ingress.
- **Origin.** Only `Router.Review`, called by the runtime for an admitted
  commitment, builds the `commitment` origin with its binding (issue,
  attempt, key, creator route). Interfaces cannot: `accept` refuses the
  origin, the binding, and any message in a review chat.
- **Isolation.** The turn runs in the commitment's own conversation
  (`work:<ISSUE>`), in a fresh native session. Scheduler control, MCP
  notifications, typing, progress, reactions and continuations are off.
  Nothing is sent to any chat.
- **Fences.** The creator is decided against the route as the turn starts:
  the creator must still be an admitted owner, and the workflow must still
  be running with this attempt reported (`Reviewable`: actual workflow
  status, not only the last published state). The check runs again as the
  turn ends: a paused, cancelled or moved-on commitment's outcome is held,
  never applied.
- **Verdict.** The first line of the whole answer is exactly `ACCEPT` or
  `REJECT`, followed by a reason. The runtime binds it to the issue and
  attempt; the answer cannot name them. The verdict grants no deploy, send
  or other authority.
- **Persistence.** The outcome is recorded with the turn's end, in the same
  transaction. The review key (`ISSUE/attempt/review[#retryN]`) is the
  message identity, so a re-executed step after a restart returns the
  recorded outcome and never starts a second turn. A restart during the
  turn records it as interrupted, with no chat notice.
- **Held, not retried.** These hold under the same key until an explicit
  `!work retry`, accept, reject or close:
  - a native approval or input request (nothing is approved, and no other
    engine, key or session is tried);
  - a refused creator;
  - a stopped review;
  - a commitment that is no longer current.
- **Bounded retry.** Technical outcomes (a time limit of 30 min, a harness
  failure, interruption by a restart, a malformed answer) are retried under
  a new key with durable backoff from 10 min, at most 3 times, then held.
- A live owner's `!work accept`, `reject` or `close` always ends the wait
  and wins over a review that finishes later.

## Assistant wakes (`assistant_work`)

A commitment admitted without `worker=` (any task, coding or not; no T3
needed) is worked by the creator's own assistant. Each wake is one keyed
server-initiated turn (`ISSUE/attempt/work/N`) of the creator's harness
choice, queued on the commitment's resource, in the commitment's own
conversation, with the persisted goal, any repair feedback and the
assistant's own last next action. It runs as the owner with the owner's
ordinary memory decision and the creator's verified native OAuth actor
from admission, so the native setup gives it its normal tools and
permissions (business tools, AgentNet, T3 when coding). Limits of this
slice: each wake is a fresh native session (not the live chat session),
and has no scheduler or Heimdall MCP control. The creator and the
attempt are revalidated as the turn starts and ends.

The answer is either `REPORT` then the evidence, which goes through the
gates, the supervisor review or the owner verdict (never accepted by the
wake), or `WAIT <1m..168h>` then the next action: DBOS waits durably,
holding no compute, and a restart resumes the wait; or `ASK` then one
question for the owner ("Asking the owner").

**Wake rules** (patch `wake-rules-v2`; tasks started before it keep the old
path, holding until `!work retry`, which moves them onto these rules). A wake
that did not finish is classified: not started, cut off, malformed,
approval, refused or stopped.

- *Not started*: retried after 10 min, doubling to 1 h.
- *Cut off* or *malformed*: the next wake is a continuation, told to check
  what was already done and not repeat it.
- *Approval* or *refused*: the task stops with one owner line.
- *Stopped* by the owner: the task stops with no line.

Caps: 3 failed wakes in a row, 2 malformed answers in a row, 3 automatic
rejections, 100 `WAIT` wakes per attempt. At a cap the task stops with one
line; `!work retry` resets the counters. The one owner line is

```
Task "<title>" (<id>) needs you: <reason>. Reply "!work retry <id>" or "!work close <id>". — heimdall
```

sent once per stop under a fixed key; a failed send never stops the task
again. A stopped wake may have acted: the owner checks its effects before
`!work retry`. Text after `!work retry ISSUE` goes to the next wake as
written.

**Asking the owner (`ASK`).** For a decision or fact only the owner has, an
OK before a risky step included. Not for Slack watch tasks or reviews: there
it is a malformed answer, as is an empty question or one over 1500
characters. The owner gets one message in the private chat (effect key
`ISSUE/ask/<attempt>/<wake>`, failover as any notice; on Slack at the DM's
top level, so it has its own thread) and no reminder. The task waits in phase
`waiting_for_owner`, without a timer and across restarts.
- *Answer by reply:* a Telegram reply to that message or a Slack message in
  its thread, or the same at a failover copy: plain text from the task's
  verified creator, still an owner, in that private chat. It goes to the task
  as written, starts no turn and is acknowledged. Anything else there keeps
  its usual meaning: `!` commands, stop words, a message with a file, a
  forward, a reply to a question already answered or closed.
- *Answer in ordinary chat:* the control action `task_answer` (issue id and
  `request_id`, no text) from the creator's live private turn. Heimdall reads
  the owner's stored messages of that turn sent since the question; an engine
  cannot supply the words. Scheduled, wake, review, employee, external and T3
  callers are refused.
- *Once:* the first answer to a question is committed with its DBOS event in
  one transaction, under the question's ID; a redelivery changes nothing and
  an answer never reaches another question. Every wake until the next valid
  `REPORT` or `WAIT` gets the question and the answer; it allows only what it
  says.
- *Meanwhile:* `!work show`, `!work list`, `task_show` and `task_list` show
  the question (its text in the private chat only). Close, pause and resume work as usual; a paused task gets the
  answer after resume; `!work retry` goes on without one (its text is passed
  on). `task_wake` answers "waiting for the owner's answer" and a finished
  T3 child's wake waits.
- *Cap:* 10 questions per attempt, then the task stops like at the other caps.
- *Limit:* the platform's message ID is stored right after the send. A crash
  between the two leaves a message whose reply is ordinary chat; use
  `task_answer` there.

**Wake now (`task_wake`, MEL-785).** A `WAIT` no longer has to run out
when the work it waits for is done: the scheduler control action
`task_wake` (issue id and stable `request_id`, nothing else; it carries no
text) ends the wait, and the next wake runs at once with its usual prompt.
The timer stays as the backup and the caps are unchanged: a woken wake
that answers `WAIT` counts toward the 100, a failed one as failed, and a
signal during a failed-wake backoff shortens it.
- *Who:* the owner's live turn, a verified external `author: human` run
  and the trusted T3 launcher (no `manage` needed: a worker it launched
  signals back). The creator, or while an owner the same person under
  another identity (a Slack-bound T3 caller waking a Telegram-made task).
  Scheduled, employee, review and wake turns stay refused. Each refusal is
  one metadata-only log line (`action task_wake refused`).
- *Which tasks:* only those worked by assistant wakes (no `worker=`, not a
  `T3-<n>` intake) that are running in the working phase. Otherwise the
  fixed answers: "paused: resume first", "held: !work retry", "closed",
  "not waiting", "not tracked here".
- *Durability:* the signal is committed to `durable.db` before the answer;
  a restart before the wake still wakes it. The DBOS key is the attempt's
  latest wake (`wake/<attempt>/<N>`), so every signal until the next wake
  starts is one event: two signals give one wake, a signal during a
  running wake gives exactly one more. The same `request_id` is answered
  from the control record. A crash between storing the signal and that
  record, then a retry after the next wake started, can give one extra
  wake.
- *Encoding:* an event with an empty kind and a `wake` marker. Every
  binary, b99e44d included, reads it as a timeout, so a database moves
  both ways between them (checked by replaying a history with a consumed
  signal in b99e44d's wake pause). A signal still queued when the task has
  moved on is skipped by this binary's other waits: no silence notice and
  an owner verdict behind it still wins (both tested); the skip in a
  review backoff covers a narrow race and is untested. Rollback limit
  (checked against b99e44d): after such a skip, an older binary replays
  that task differently and DBOS marks it failed (`UnexpectedStep`);
  coming back to this binary does not repair it.

**T3 intake** (hooks in [deploy/t3-intake](../deploy/t3-intake/README.md)).
A T3 session's hooks call the scheduler control actions `task_intake`
(event `prompt_submit`) and `task_intake_done` (event `stop`) with the
thread id only. They are accepted from the trusted T3 launcher only
([external-origin.md](external-origin.md)), need no `manage`, and are not
in discovery or the MCP tool enum. Each owner request in a T3 thread
becomes a tracking-only task `T3-<n>` (table `heimdall_t3_intakes` in
`durable.db`; `T3-` ids are reserved). Ownership is T3's per-message
`createdBy=user` when present; on T3 v0.1.5, which marks only the thread,
the thread's `createdBy=user` (weaker: an agent message in an owner thread
counts as the owner's, and the task's brief says so). It closes quietly
when the run completes, is cancelled or rolled back, or a newer request
supersedes it; an interrupted or failed run makes it an active task under
the wake rules. With `t3_tracking` it follows later runs and children,
yields when active, and missed requests are reconciled (see "Hub T3
tracking"). `mcp:launch:` and agent-created threads are never admitted.
Requires `durable.t3_command`; one intake or tracking read may take up to
90 s (a large thread takes about 20 s to show). Laptop-local T3 sessions
are not covered.

Admission without typing `!work add`: during a live owner request, the
assistant can call the existing `heimdall_scheduler` control with
`task_add` (Linear issue id, one-line title, stable `request_id`),
`task_list` or `task_show`, and change its own task with `task_pause`,
`task_resume` or `task_close` (issue id and stable `request_id`; a close is
keyed by that `request_id`, as a chat close is by its message), or wake it
now with `task_wake` (see "Wake now"). The control binds the caller as for jobs
(kernel peer, the active turn's generation, matching stored live ingress,
owner now, Slack re-verified): creator, conversation, privacy and OAuth
actor are that turn's, never arguments. The same `request_id` is answered
once from the existing control record (turn dedupe, not exactly-once of
arbitrary effects); a changed request under it is refused. A title cannot
carry a worker, resource, gate or next step, and verdicts, retries,
pauses and closes stay owner `!work` commands. Scheduled, employee,
review and wake turns cannot admit (wakes have no scheduler control).

Automatic intake: with `assistant_work` on and the scheduler control
configured (and listening), every live owner request turn carries
`scheduler.TaskNote`, resumed native sessions included (sessions from
before intake still learn it); the jobs note stays first-message only.
It tells the assistant to `task_add` once when it accepts work from the
owner's own request that needs follow-through after its answer, using the
request's Linear issue (found or created with its own Linear tools), and
never for questions, work finished in the answer, unrequested backlog or
forwarded text; tracking grants no permission. The model only decides
whether it accepted work; who, where and privacy stay bound by the
control, so employee, scheduled, review, wake and MCP-notification turns
never get the note and cannot admit. Test:
`TestOwnerRequestAdmitsDurableTaskWithoutWork` (ordinary request admitted,
question not, owned next wake, restart keeps it with no second admission
or wake, same issue under a new request_id is the existing task) and
`TestTaskNoteOnlyForOwnerIntake`. The note is a model instruction: it is
best-effort, not mechanical detection of every request.

## Hub T3 tracking (`t3_tracking`)

Off by default. Owner, 2026-11-20: any coding work an owner agent starts
in T3 is tracked to completion and never lost; child thread ids must not
live only in model text. With `durable.t3_tracking`:

- **Children are recorded.** In a wake of an assistant-worked task, the
  router decodes the engine's own native results of `t3_thread_launch`,
  `delegate_task` and `t3_thread_send` (any MCP alias: matched by the tool
  name after the last `__`; the hub's alias is not verified live), never
  the model's text, and records each child in `durable.db`
  (`heimdall_t3_children`) as the call finishes, so a wake cut off later
  still leaves them. Shapes are T3's own (app 0.1.x bundle):
  launch `{threadId, projectId, runId|null}`; delegate `{taskId,
  childThreadId|null, remoteChild?, childRunId|null, status}`; send
  `{threadId, runId, …}`. Only ids and statuses are stored, never a
  message (the watcher's recorded reads too). A child with a thread and a
  run is one row per (thread, environment, run); any other (no run, or no
  thread) is one row per delegated task id, else per native call id. A failed or denied call started
  nothing and is skipped; a send whose result names no thread is bound to
  the `threadId` of its own arguments; any other result naming no thread is
  recorded as *unbound* (visible, with its delegated task id).
- **Shown.** Every later wake prompt and `!work show` list the newest 50,
  oldest first, saying how many older ones are left out.
- **Watched.** A child on this host (no `environmentId`, `t3_command` set)
  is followed read-only by its own workflow (`heimdall.t3child`, one per
  row), backing off from `observe_seconds` to 10 min. Its run has ended
  when it is not active, nothing waits for an answer, and it has its own
  reply among the latest messages, or is the latest run with a terminal
  status, or a later run started (`runCount`) after it was seen. Another
  run is never taken for it: a send queued behind a busy thread's run
  still waits, and a send whose result named no run is recorded but not
  watched (only a new thread, launched or delegated, takes the first run
  it shows). It then marks the child and sends the task's wake signal
  itself (the `task_wake` signal), so the task's `WAIT` ends with one
  wake: the key is chosen in one step and sent in the next, so a crash
  between them re-sends the same key. A task that cannot take it now
  (paused, held, not in its working phase, a read error) is asked again
  with backoff until it does, closes, or starts a later wake on its own
  (which lists the child). A read error or an unknown status keeps
  watching; the watcher ends when the task closes. Every active row is
  watched again at startup (the watcher's id is the row's, so a recorded
  watcher is never run twice and one whose start was lost starts). A
  child with no T3 CLI here (also when `t3_command` is removed later: the
  watcher then ends cleanly) is recorded but not watched (the wake timer
  stays the backup).
- **Remote children (MEL-857).** The host CLI's `thread show` has no
  environment argument and T3's `/mcp` takes only its own CLI's sessions,
  so a child in a linked environment (`environmentId`) is checked by
  short keyed turns of the task creator's harness instead
  (`ISSUE/attempt/child/<row>/wait/N`, in the task's own conversation,
  under the wait fence: the task working its current attempt). Each asks
  for one native `t3_thread_wait` with the child's `threadId`,
  `environmentId`, its run (none while unknown: a new thread takes the run
  the first result names) and a 5 s timeout; only the engine's decoded
  result counts, matched by the tool's own name under any MCP alias. The
  delay doubles from `observe_seconds` to 1 h. A task that cannot take a
  check now (paused, held, between phases) is asked again later,
  uncounted; a failed check counts and keeps watching, and never stops or
  holds the task. When T3's terminal status (not timed out) shows the run
  ended, the child is marked and the task's wait ends once, as for a local
  child. After 48 counted checks the child is marked "not watched: still
  not finished after 48 checks; read it yourself" and the task is woken
  once. Wake prompts say to pass the environmentId when reading such a
  child. On with `t3_tracking` and `assistant_work`; without them a remote
  child stays "in environment …: not watched here". A restart
  continuation T3 names for the child's run is followed as its run. Each
  check is a fresh owner harness turn, queued alone behind the task's other
  turns (commitment turns never batch or steer); an environment that is
  offline fails its checks, so about 42 hours of wall time reaches the cap.
  Rows recorded before this change are not re-armed. Fake-harness tested
  only. Unverified live: whether T3 returns a queued
  send's run before it starts, and a run that ended between two reads
  with no reply of its own and no later run is not seen to end (the wake
  timer covers it).
- **T3 intake follows the thread.** An intake admitted with the flag (frozen
  in its input as `follow`, so a later flag change never alters its
  history) follows the thread's later runs instead of closing on them, and
  closes quietly only when the thread is idle (no active run, no pending
  request) with no pending background tasks (`pendingBackgroundTasks`; a
  monitor counts only when `awaited`) and its last run completed, was
  cancelled or rolled back. A last run that failed or was interrupted makes
  it an active task, as before. A later run is never charged to an older
  request: when the thread's latest owner request is not the admitted one
  (T3's message id, else its run), the intake closes quietly as
  superseded; the newer request has its own intake. Without per-message
  marks every user-role message counts as the owner's, so there only the
  admitted run itself makes the request active.
- **An active intake yields.** A newer owner request in the same thread (a
  new intake) closes an active (no longer tracking) intake with one line to
  the owner's private chat:
  `Task "<title>" (T3-<n>) stopped: a newer request in the same T3 thread replaced it. — heimdall`.
  Only the same creator's newer request admitted by T3's own per-message
  `createdBy=user` mark counts: one known by the thread's mark alone (an
  agent's report back into the thread carries it too) never stops an
  active task. A tracking intake still closes quietly.
- **Downtime reconcile.** A hook fired while Heimdall was down is lost. At
  each start Heimdall lists (`thread list --project <id> --json`; a failed
  list is read again, backing off, up to 8 times) the T3 projects of
  requests from the last 7 days and runs the ordinary intake probe for each
  thread created by the owner (`createdBy=user`, no parent, not
  `mcp:launch:`) changed since Heimdall was last alive (a heartbeat in
  `durable.db` every minute and at shutdown; with none recorded, nothing is
  reconciled), newest first, at most 20 per project (a log line counts the
  rest). It is bound to the trusted T3 owner as the scheduler control
  binds it now (`scheduler.control.trusted_t3`: the owner's registered
  private conversation, a current owner, a Slack owner verified live, whose
  OAuth actor is that check's), never to a stored request, and asked again
  as each request is admitted; with no such owner nothing is admitted. The
  probe still decides from T3's own
  marks, and here only a per-message `createdBy=user` mark admits (never
  the thread's mark alone: without the hook's timing it is too weak); its
  (thread, message, run) row makes a repeat a no-op. A reconciled task
  works only if its run ended interrupted or failed, and each wake
  revalidates its creator. A failure
  is one metadata-only log line. Threads in a project Heimdall never took a
  request from are not found. Limit: T3 lists a thread's last change
  (`updatedAt`), not its runs' start, so a thread only renamed or organized
  during the downtime is probed too.

Known limit: the T3 checked here (laptop, 2026-11-20) marks only threads,
not messages, so yielding and reconcile admit nothing until T3 marks each
message. Interrupted runs report to the private chat as today; reporting
into a hub-local T3 thread waits for an owner decision.

## Dispatch (`t3_dispatch`)

Each attempt is dispatched by one server-initiated turn of the creator's
harness choice, in the commitment's own conversation (`work:<ISSUE>`), with
the creator's verified native OAuth actor from admission: the harness uses
its own native T3 MCP tools, unchanged (owner Pi turns get `t3` from the
owner's native `mcp.json` and sign-in; see owner-slack-read.md). The turn
asks for exactly one `t3_thread_send` to the owner-selected
`worker=t3:<thread>[@<environment>]`, mode `queue`, with clientRequestId
`ISSUE/attempt/dispatch` and the authorized message.
- **Evidence is native.** The engine's own decoded tool call and result
  (Pi `tool_execution_*`, including codemode-nested calls; Claude
  `tool_use`/`tool_result`; Codex `mcpToolCall`) is the receipt, captured
  only for that tool and only in dispatch and wait turns. Its thread,
  environment, clientRequestId, mode and exact message must match; its
  result must be a send receipt for the thread. The model's answer is
  never read.
- **Held, never replayed:** no bound native call, a call bound to anything
  else, a native error or denial, a native approval request, a stale
  creator, a timeout or a restart during the turn. `!work retry` runs a new
  turn under a new key with the same clientRequestId.
- **Idempotency is native only within one namespace.** T3 dedupes a
  clientRequestId within the caller's credential: here the creator's T3
  OAuth sign-in (`client:<session>`). A new sign-in is a new namespace.
  Heimdall's own key (the turn's message identity and the dispatch claim)
  never starts a second turn for a key.
- **Completion.** A worker the local observer cannot read (another
  environment) is checked by short keyed wait turns (`ISSUE/attempt/wait/N`):
  one native `t3_thread_wait` for the receipt's run with a 5 s timeout, so no
  harness is held while waiting. DBOS waits between checks (from
  `observe_seconds`, doubling to 10 min) and takes owner events. Only T3's
  terminal run statuses (completed, failed, cancelled, interrupted,
  rolled_back) finish; preparing, queued, starting, running and waiting
  keep waiting; anything else holds. A finished run's result is then read
  by a keyed read turn (`ISSUE/attempt/read/N`): native `t3_thread_read`
  of the same thread and environment, paged to the timeline's end, cut-off
  text read on by `itemId`/`textOffset`. The body is the last assistant
  message whose `runId` is the dispatched run, in that thread; no such
  message, another run's, an incomplete one or no bound read holds
  (`!work retry` reads again). That body is the report's evidence for the
  verifier, still unaccepted.

## Configuration

```json
{"durable": {"enabled": true, "linear_workspace": "mellanni", "supervisor_review": true, "assistant_work": true,
  "t3_dispatch": true, "t3_tracking": true,
  "resources": {"default": {"per_worker": 1}, "contabo": {"concurrency": 3, "rate_limit": 2, "rate_period_seconds": 60}}}}
```

Each resource is a DBOS queue that limits **dispatch only**:
- `concurrency`: dispatches running at once;
- `per_worker`: concurrency per worker partition (default 1);
- `rate_limit`: dispatch starts per period.

DBOS v1.8.0 counts a queued workflow against its queue for its whole life,
including durable waits (test `TestDBOSQueueCountsWaitingWorkflows`). A
queued commitment waiting days for a report would hold the slot, so
commitments are not queued: a stalled commitment holds no slot
(`TestStalledCommitmentHoldsNoSlot`, one slot). Dispatches over capacity
stay visible as queued, never dropped or paused.

## Upgrade policy

`AppVersion` (`heimdall-durable-1`) is pinned and never follows the build
revision, because DBOS recovers only workflows of the running application
version.
- A change to *which steps run or their order* ships behind `dbos.Patch`,
  then `dbos.DeprecatePatch`. Old paths are removed only after older
  workflows finish.
- `Patch` returns false only for a workflow that already recorded a step at
  that position. Put patches before steps that old workflows have passed
  (see the test).
- Run only one Heimdall process per data dir.
- `t3_tracking` changes no recorded step of an existing workflow: an
  intake's follow mode is frozen in its input, and children are watched by
  their own workflows (`heimdall.t3child`, `heimdall.t3reconcile`). Rollback
  limit: an older binary does not know those workflows (DBOS cannot recover
  them) and replays a following intake differently (it may be marked
  failed). Remote child watchers (MEL-857) record
  steps the local path does not have: a binary without them recovers such a
  watcher on the local path, which no longer matches its recorded steps,
  and its re-arm skips remote rows, which stay `active` without a watcher.
- Private notices and watch-hold alerts need no patch: both are frozen in
  the commitment's input (`notify`, `hold_alert`), so a workflow admitted
  before them replays its history unchanged. Rolling back to a binary
  without them is safe for the databases, with three limits:
  - it ignores `notify`: later notices of those tasks go to the chat they
    were added in again;
  - it does not follow failover links: a task waiting on a failed notice
    sees `failed` and is held until `!work retry`. Copies already queued are
    still delivered;
  - it does not know the `hold-alert` step: a watch task that recorded one
    no longer matches its history and DBOS marks it failed
    (`UnexpectedStep`). Before rolling back, close the held watch tasks
    (`!work list`, `!work close`).
- `ASK` and retry text need no patch: no recorded history holds an `ASK`
  result, and retry text only changes a later wake's input, which DBOS does
  not compare on replay (checked by opening a database recorded by 15ddf47).
  No table changed: the claim is a row in `heimdall_dispatch_claims`,
  message IDs are in the outbound row's `extra`. Rollback limit to 15ddf47:
  a task that has asked a question, answered or not, no longer matches its
  history there and DBOS marks it failed (`UnexpectedStep`). Before rolling
  back, let those tasks finish or `!work close` them. Tasks that never asked
  are unaffected.
- `wake-rules-v2` is such a patch: workflows started before it keep the old
  hold-until-retry path until `!work retry` moves them onto the wake rules.

## Not qualified (what still blocks autonomous follow-through)

1. **Observation (implemented, qualified on the laptop only).** The T3
   observer was checked against real `t3 thread show --json` output from
   the same OS user on the laptop, through the app's temporary AppImage
   mount. The installed `~/.t3/bin/t3` shim is stale (its target is
   missing).

   Production needs:
   - a restart-stable installed CLI path on the host where Heimdall runs;
   - that CLI must reach the T3 server that owns the worker's thread, as
     the same user.

   Neither is verified on the hub. Never configure an ephemeral mount path.
2. **Dispatch and linked completion (implemented, synthetic tests only).**
   Fake engines emit the native tool events; no real T3 send or wait ran.
   Not verified here: the hub's owner Pi `t3` sign-in, its exposure
   (direct or codemode) and that Pi's RPC stream carries codemode-nested
   tool events as documented. Native dedupe holds only within one T3
   sign-in.
3. **Acceptance verdict (implemented, laptop tests only).** See "Supervisor
   review". Its tests use the fake harness, so it is not qualified against
   a live engine or route.

Later slices:
- Linear writes (retire, comment);
- dashboard projection;
- a read-only CLI listing.
