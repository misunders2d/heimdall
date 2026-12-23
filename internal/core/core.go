// Package core holds Heimdall's caller identity, role, mode and message
// types. Nothing here comes from message text: interfaces construct
// principals from platform-verified data only.
package core

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// Role is what a verified caller may run as.
type Role string

const (
	RoleOwner    Role = "owner"    // hub admin authority; owners fallback for non-hub
	RoleEmployee Role = "employee" // admitted non-admin: non-root
)

// Mode decides who gets memory.
type Mode string

const (
	ModeCorporate Mode = "corporate" // Memento remains owner-only
	ModePersonal  Mode = "personal"  // only the owner gets memory
)

// Memory is owner-only in every mode. Employee business knowledge is not Memento.
func Memory(mode Mode, role Role, p Principal) bool {
	return role == RoleOwner
}

// Platforms with identity rules of their own.
const (
	PlatformTelegram = "telegram"
	PlatformSlack    = "slack"
)

// Principal is a caller as verified by its interface: the platform's
// authenticated identity, never a display name or anything a sender wrote.
// Telegram: the numeric user ID. Slack: the email Slack verified live for a
// member of the bot's own workspace, which is the Slack identity (see
// SlackPrincipal); any other Slack caller cannot be identified. Email and
// KeyID also travel with the caller to the harness.
type Principal struct {
	SlackUserID string `json:"slack_user_id,omitempty"` // live verified Slack user, admission/authority aliases only
	Platform    string `json:"platform"`                // telegram, slack, agentnet, local
	ID          string `json:"id"`                      // verified identity; Slack: the email
	Name        string `json:"name,omitempty"`          // display only, never authority
	Email       string `json:"email,omitempty"`         // interface-verified email (Slack), or ""
	Team        string `json:"team,omitempty"`          // Slack workspace (team ID) that verified the caller, or ""
	KeyID       string `json:"key_id,omitempty"`        // verified signing key ID (AgentNet), or ""
}

// Key is the principal's identity, platform:id: what the owner list holds
// and what sessions are kept per.
func (p Principal) Key() string { return p.Platform + ":" + p.ID }

// SameAccount reports whether p and q are one verified platform account. A
// Slack email can move to another member, so there the member ID and the
// workspace decide too, and an unknown member ID matches nothing.
func (p Principal) SameAccount(q Principal) bool {
	return p.Key() == q.Key() && (p.Platform != PlatformSlack || p.SlackUserID != "" && p.SlackUserID == q.SlackUserID && p.Team == q.Team)
}

// SlackPrincipal is a Slack caller identified by the email Slack verified
// in workspace team. Only the Slack interface's verification builds one
// for a live caller.
func SlackPrincipal(email, team, name string) Principal {
	e := NormalizeEmail(email)
	return Principal{Platform: PlatformSlack, ID: e, Name: name, Email: e, Team: team}
}

// NormalizeEmail is the form emails are compared in.
func NormalizeEmail(s string) string { return strings.ToLower(strings.TrimSpace(s)) }

// ParsePrincipalKey validates an owner-list entry of the form platform:id.
// Telegram IDs are numeric; Slack IDs are emails, returned normalized.
func ParsePrincipalKey(key string) (Principal, error) {
	platform, id, ok := strings.Cut(key, ":")
	if !ok || !validToken(platform) || id == "" || strings.ContainsAny(id, " \t\r\n") {
		return Principal{}, fmt.Errorf("principal %q must be platform:id", key)
	}
	switch platform {
	case PlatformTelegram:
		if !numeric(id) {
			return Principal{}, fmt.Errorf("principal %q: a Telegram ID is the numeric user ID", key)
		}
	case PlatformSlack:
		p := SlackPrincipal(id, "", "")
		if !strings.Contains(p.ID, "@") {
			return Principal{}, fmt.Errorf("principal %q: a Slack principal is the caller's verified email", key)
		}
		return p, nil
	}
	return Principal{Platform: platform, ID: id}, nil
}

func numeric(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return s != ""
}

func validToken(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

// Access uses Pi files on the hub; Owners is the explicit non-hub fallback.
type Access struct {
	Dir    string // nonempty: Pi files are the sole admission and admin authority
	Mode   Mode
	Owners map[string]bool // principal keys
}

// Role returns p's role, or false when p cannot be identified (fail
// closed): no verified identity, a Telegram ID that is not numeric, or a
// Slack caller without a verified email that is its ID and the workspace
// that verified it.
func (a Access) Role(p Principal) (Role, bool) {
	if p.Platform == "" || p.ID == "" {
		return "", false
	}
	switch p.Platform {
	case PlatformTelegram:
		if !numeric(p.ID) {
			return "", false
		}
	case PlatformSlack:
		if p.Email == "" || p.ID != NormalizeEmail(p.Email) || p.Team == "" {
			return "", false
		}
	}
	if a.Dir != "" {
		r, _, ok := a.Decide(p, ConvKey{})
		return r, ok
	}
	if a.Owners[p.Key()] {
		return RoleOwner, true
	}
	return RoleEmployee, true
}

// ConvKey identifies a conversation: interface + chat + thread. One turn
// runs at a time per key.
type ConvKey struct {
	Interface string `json:"interface"`
	Chat      string `json:"chat"`
	Thread    string `json:"thread,omitempty"`
}

func (k ConvKey) String() string {
	if k.Thread == "" {
		return k.Interface + "/" + k.Chat
	}
	return k.Interface + "/" + k.Chat + "/" + k.Thread
}

// Message origins. A scheduled job carries its creator as From and is
// authorized against the access list when it fires. A commitment review is
// built only by the router for the durable runtime (Router.Review), never
// by an interface; it carries the commitment's creator, revalidated as its
// turn starts.
const (
	OriginLive       = "live"
	OriginScheduled  = "scheduled"
	OriginCommitment = "commitment"
)

// RetiredSecretaryThread reports a conversation of the removed Telegram
// Secretary Mode (owner, 2026-12-06): thread biz<chat> of the owner's DM,
// where a contact's text ran as the owner. Rows older versions stored there
// (origin live or secretary) are settled at startup without running, never
// count as the owner's private ingress, and nothing new is accepted there.
func RetiredSecretaryThread(k ConvKey) bool {
	return k.Interface == PlatformTelegram && strings.HasPrefix(k.Thread, "biz")
}

// RetiredSecretaryOrigin reports where a job created by the removed
// Secretary Mode was stored as created (its thread, or in some older rows
// its chat, biz<chat>). Such a job never runs or delivers, to any
// destination: it is fenced at startup and before every dispatch.
func RetiredSecretaryOrigin(k ConvKey) bool {
	return RetiredSecretaryThread(k) || k.Interface == PlatformTelegram && strings.HasPrefix(k.Chat, "biz")
}

// Inbound is one message from an interface.
type Inbound struct {
	// ConversationWork marks ordinary Slack text offered under a configured rule.
	// It is set by the Slack adapter, never parsed from the message.
	ConversationWork          *SlackWatchRef
	MCPControl                bool   // set only by router eligibility rewrite
	SlackPrivateOwnerVerified bool   // live owner + conversations.info verified 1:1 DM
	SlackReadVerified         bool   // private owner verification AND owner_slack enabled
	SlackOwnerTag             bool   // owner role + his bot tag seen via his own token
	OAuthActor                string // interface-verified native OAuth actor; never role authority
	OAuthInstallation         string // bot installation, from auth.test

	Conv   ConvKey
	MsgID  string // interface message ID, unique within Conv.Interface+Conv.Chat
	From   Principal
	Origin string
	Text   string
	At     time.Time
	// Private is set by the interface for a one-to-one chat between the
	// caller and the bot (Telegram private chat, Slack DM). Tools allow
	// private actions such as MCP sign-in only there.
	Private bool
	// Context is what the interface adds around Text for the harness, such
	// as the message being replied to or a forward's origin. It is shown
	// before Text and is never parsed for commands or identity.
	Context string
	// ReplyToBot is the ID of the message a private plain-text message (no
	// file, no forward) replies to, as the platform says: a Telegram reply to
	// the bot's message, or a Slack thread's root (which may be anyone's).
	ReplyToBot string
	// InterfaceReply is a trusted adapter warning, answered durably without a harness.
	ControlIngress int
	InterfaceReply string
	// Attachments are the files the message carried (and the message it
	// replies to), as the interface stored them.
	Attachments []Attachment
	// Group marks one part of a message the platform delivers in several
	// (a Telegram album: its media_group_id). The router holds a caller's
	// parts of one group until none has arrived for a moment, then handles
	// them as one message.
	Group string
	// Ambient marks an unaddressed group message kept as bounded, untrusted
	// context. An opted-in Slack conversation may also offer it for work.
	Ambient bool
	// Announce says a part of Group from From is on its way (the interface
	// is downloading its files), so the router keeps holding the group. It
	// carries no message and is never stored.
	Announce bool
	// Run is set on a scheduled job's message (Origin scheduled): its run,
	// and where the reply goes.
	Run *ScheduledRun
	// Review is set on a commitment review (Origin commitment): the
	// admitted commitment and attempt it reviews, and the creator's route.
	Review *Review
}

// SlackWork records the requester separately from the owner authorizing the work.
type SlackWork struct {
	Requester Principal  `json:"requester"`
	Rule      string     `json:"rule"`
	Watch     SlackWatch `json:"watch,omitzero"`
	Via       string     `json:"via,omitempty"` // Slack authorization that received the request
	MessageTS string     `json:"message_ts,omitempty"`
	AnswerAt  int64      `json:"answer_at,omitempty"` // earliest watch launch, Unix milliseconds
}

// SlackWatch is the effective owner grant for one channel or root thread.
// Revision zero denotes a legacy grant from the startup config.
type SlackWatch struct {
	Thread       string `json:"thread,omitempty"`
	Mode         string `json:"mode,omitempty"`
	Rule         string `json:"rule,omitempty"`
	DelaySeconds int64  `json:"delay_seconds,omitempty"` // zero uses the default for answer watches
	Revision     int64  `json:"revision,omitempty"`
	Changed      int64  `json:"changed,omitempty"`
}

const (
	SlackWatchOff          = "off"
	SlackWatchAnswer       = "answer"
	SlackWatchWork         = "work"
	DefaultSlackWatchDelay = 2 * time.Minute
)

func (w SlackWatch) Delay() time.Duration {
	if w.Mode == SlackWatchAnswer && w.DelaySeconds == 0 {
		return DefaultSlackWatchDelay
	}
	return time.Duration(w.DelaySeconds) * time.Second
}

var ErrSlackWatchRevoked = errors.New("slack: watch is no longer authorized")
var ErrSlackOwnerReplied = errors.New("slack: the owner replied")

// ErrFileMaybeSent marks a delivery failure of a row whose file may already
// be in the chat (File.MaybeSent): it is never copied elsewhere.
var ErrFileMaybeSent = errors.New("file may already be sent")

// SlackWatchRef is enough to fence a queued delivery after an owner edit.
type SlackWatchRef struct {
	Thread   string `json:"thread,omitempty"`
	Revision int64  `json:"revision,omitempty"`
	Via      string `json:"via,omitempty"`
}

func (w SlackWatch) Ref() SlackWatchRef {
	return SlackWatchRef{Thread: w.Thread, Revision: w.Revision}
}

func (w SlackWatch) Matches(ref SlackWatchRef) bool {
	return w.Thread == ref.Thread && w.Revision == ref.Revision
}

// Review binds a supervisor review turn to one durable commitment attempt.
// Its conversation is the commitment's own (ReviewChat), isolated from the
// creator's chats and from scheduled runs; nothing is sent there.
type Review struct {
	SlackWork *SlackWork `json:"slack_work,omitempty"`
	Issue     string     `json:"issue"`
	Attempt   int        `json:"attempt"`
	Key       string     `json:"key"` // the durable effect identity; also the MsgID
	Target    ConvKey    `json:"target"`
	Private   bool       `json:"private,omitempty"`
	// Worker is set for a dispatch turn: the creator's harness sends the
	// attempt's brief to this owner-selected T3 thread with its own native
	// T3 tool, and answers with the tool's receipt.
	Worker string `json:"worker,omitempty"`
	// Request is the dispatch's native clientRequestId, and Message the
	// exact authorized message the native send must carry.
	Request string `json:"request,omitempty"`
	Message string `json:"message,omitempty"`
	// Run is set for a wait turn: the harness waits, read-only, for this
	// dispatched run of Worker with its native T3 tool.
	Run string `json:"run,omitempty"`
	// Read (with Run) is a result turn: after a terminal wait the harness
	// reads Run's own assistant result with its native t3_thread_read.
	Read bool `json:"read,omitempty"`
	// Work is an assistant wake: the creator's own assistant does the
	// commitment's next step with its normal tools and reports or waits.
	Work bool `json:"work,omitempty"`
	// Child (with Worker t3:<thread>@<environment>) is a remote T3 child
	// check: the harness waits briefly for the child's run (Run, or the
	// first run the wait names when empty) with its native t3_thread_wait.
	Child bool `json:"child,omitempty"`
}

// ReviewChat is the chat of issue's own review conversation.
func ReviewChat(issue string) string { return "work:" + issue }

// IsReview reports a commitment review's own conversation.
func (k ConvKey) IsReview() bool { return strings.HasPrefix(k.Chat, "work:") }

// ScheduledRun is the job run a scheduled message starts. Its conversation
// is the job's own (SchedChat), so runs of one job never overlap; replies
// go to Target.
type ScheduledRun struct {
	Job     string  `json:"job"`
	Run     int64   `json:"run"`
	Attempt int     `json:"attempt,omitempty"`
	Target  ConvKey `json:"target"`
}

// SchedChat is the chat of job's own conversation, on its target's interface.
func SchedChat(job string) string { return "sched:" + job }

// IsSched reports a scheduled job's own conversation.
func (k ConvKey) IsSched() bool { return strings.HasPrefix(k.Chat, "sched:") }

// Attachment is a file a message carried. The interface downloads it into
// Heimdall's own storage (Stored); when the turn starts the router copies it
// into the turn's directory, owned by the turn's OS user, and tells the
// harness where it is. Name, MIME and Kind come from the sender's platform
// and are display only.
type Attachment struct {
	Kind   string `json:"kind"` // photo, document, voice, audio, video, video_note
	Name   string `json:"name"`
	MIME   string `json:"mime,omitempty"`
	Size   int64  `json:"size,omitempty"`
	Source string `json:"source,omitempty"` // "message", or "reply_to_message"
	Stored string `json:"stored,omitempty"` // Heimdall's copy; "" when it could not be downloaded
	Note   string `json:"note,omitempty"`   // what the harness is told instead when Stored is ""
}

func (in Inbound) Validate() error {
	switch {
	case in.Conv.Interface == "" || in.Conv.Chat == "":
		return errors.New("inbound message without interface or chat")
	case in.MsgID == "":
		return errors.New("inbound message without message ID")
	case in.From.Platform == "" || in.From.ID == "":
		return errors.New("inbound message without verified sender")
	case in.Origin != OriginLive && in.Origin != OriginScheduled && in.Origin != OriginCommitment:
		return fmt.Errorf("inbound message with unknown origin %q", in.Origin)
	case RetiredSecretaryThread(in.Conv):
		return errors.New("message in a retired Telegram Secretary conversation")
	case (in.Origin == OriginCommitment) != (in.Review != nil):
		return errors.New("commitment review without its binding")
	case in.Review != nil && (in.Run != nil || in.Conv.Chat != ReviewChat(in.Review.Issue) || in.MsgID != in.Review.Key || in.Conv.Interface != in.Review.Target.Interface):
		return errors.New("commitment review outside its own conversation")
	case in.Review == nil && in.Conv.IsReview():
		return errors.New("message in a commitment review conversation")
	}
	return nil
}

// Outbound is one reply to deliver.
type Outbound struct {
	// SlackOwnerMention is a verified owner ID set by the conversation-work path.
	SlackOwnerMention string
	SlackWatch        SlackWatchRef
	Window            *DeliveryWindow // optional schedule for delivery attempts, including retries
	CreatedAt         time.Time       // durable queue creation time, bounds reconciliation
	// SlackOwnerTag carries the answered message's admission: only then may
	// Slack post through the owner's token where the bot is absent.
	SlackOwnerTag bool

	ID      int64 // stable outbound row ID, set by delivery
	TurnID  int64 // originating turn, zero for commands
	Attempt int   // prior delivery attempts

	Conv    ConvKey
	ReplyTo string // interface message ID being answered, if any
	Text    string
	// Formatted marks a harness's answer, written for the interface's
	// prompt note (Telegram Markdown). Heimdall's own text is plain.
	Formatted bool
	// Reactions are set on messages of the conversation, after Text (which
	// may then be empty).
	Reactions []Reaction
	// File is a file to send instead of text.
	File *File

	// Failover is the principal key of the owner this reply is for: when its
	// destination fails for good, a copy goes to that owner's own private
	// chats. Empty (employees, Slack watches): the failure stands. Tried
	// names the chats (interface/chat) that already failed. FailoverMember
	// and FailoverTeam are a Slack owner's verified member ID and workspace:
	// the email in the key may belong to another account later. SetFailover
	// sets all three.
	Failover       string
	FailoverMember string
	FailoverTeam   string
	Tried          []string
	// PrivateTo is the principal key whose own private chat Conv is, for a
	// row Heimdall addressed there itself (task notices, alerts, private
	// copies): the interface checks it is still theirs before each send.
	PrivateTo string
	// Question is the ID of the durable task question this message asks its
	// owner (kept by a failover copy): a reply to it there is the answer.
	Question string
	// Sent, when set (questions only), is told the platform's ID of each
	// message this row became, as soon as it is known. Never stored.
	Sent func(id string)
}

// SentAs tells Sent the platform's ID of one posted message.
func (o Outbound) SentAs(id string) {
	if o.Sent != nil && id != "" {
		o.Sent(id)
	}
}

// SetFailover makes p the owner the reply is for; the zero Principal is nobody.
func (o *Outbound) SetFailover(p Principal) {
	o.Failover, o.FailoverMember, o.FailoverTeam = "", "", ""
	if p.Platform == "" {
		return
	}
	o.Failover = p.Key()
	if p.Platform == PlatformSlack {
		o.FailoverMember, o.FailoverTeam = p.SlackUserID, p.Team
	}
}

// FailoverOwner is the owner SetFailover stored; false when there is none.
func (o Outbound) FailoverOwner() (Principal, bool) {
	p, err := ParsePrincipalKey(o.Failover)
	if err != nil {
		return Principal{}, false
	}
	p.SlackUserID, p.Team = o.FailoverMember, o.FailoverTeam
	return p, true
}

// FailsOver reports whether the reply, once it failed for good, may be copied
// to its owner's private chats. Slack watch replies, and files that may
// already be in their chat, never are.
func (o Outbound) FailsOver() bool {
	return o.Failover != "" && o.SlackOwnerMention == "" && o.SlackWatch == (SlackWatchRef{}) && (o.File == nil || !o.File.MaybeSent)
}

// File is a file a harness left for the chat: Heimdall's own copy, which
// the router removes once the reply is sent or has failed.
type File struct {
	Path string `json:"path"`
	Name string `json:"name"` // as the harness named it; display only
	MIME string `json:"mime,omitempty"`
	// Caption is the harness's caption for the file, in the interface's
	// reply markup (as a Formatted reply), sent with the file as one
	// message. Scrubbed like the reply.
	Caption string `json:"caption,omitempty"`
	// MaybeSent: an earlier try may have posted the file, so a later one
	// only says so and never sends it again (store.FileMaybeSent).
	MaybeSent bool `json:"maybe_sent,omitempty"`
}

// Reaction is an emoji reaction on one interface message.
type Reaction struct {
	MsgID string `json:"msg"`
	Emoji string `json:"emoji"`
}

// RunAs is the OS account a role's turns run under.
type RunAs struct {
	User string `json:"user"`           // OS user name; owner is root in production
	Dir  string `json:"dir,omitempty"`  // harness working directory; default: the user's home
	Path string `json:"path,omitempty"` // PATH for finding and running harnesses; default: derived
}
