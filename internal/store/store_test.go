package store

import (
	"database/sql"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/misunders2d/heimdall/internal/core"
)

func open(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "h.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

var conv = core.ConvKey{Interface: "x", Chat: "c", Thread: "t"}

func msg(id string) core.Inbound {
	return core.Inbound{Conv: conv, MsgID: id, From: core.Principal{Platform: "x", ID: "u"}, Origin: core.OriginLive, Text: "hi " + id}
}

func TestInboundDedupeAndPending(t *testing.T) {
	s := open(t)
	a, dup, err := s.AddInbound(msg("1"))
	if err != nil || dup {
		t.Fatal(err, dup)
	}
	if _, dup, _ = s.AddInbound(msg("1")); !dup {
		t.Fatal("duplicate stored twice")
	}
	if _, _, err = s.AddInbound(msg("2")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartTurn(conv, core.RoleOwner, "x:u", "1", []int64{a.ID}, ""); err != nil {
		t.Fatal(err)
	}
	p, err := s.Pending()
	if err != nil || len(p) != 1 || p[0].MsgID != "2" {
		t.Fatalf("pending = %+v, %v", p, err)
	}
	if _, err := s.StartTurn(conv, core.RoleOwner, "x:u", "1", []int64{a.ID}, ""); err == nil {
		t.Fatal("a running message joined a second turn")
	}
}

func TestRecoverInterruptsRunningTurnsOnce(t *testing.T) {
	s := open(t)
	a, _, _ := s.AddInbound(msg("1"))
	b, _, _ := s.AddInbound(msg("2"))
	c, _, _ := s.AddInbound(msg("3"))
	d, _, _ := s.AddInbound(msg("4"))
	// An employee turn: an owner run would continue instead.
	turn, _ := s.StartTurn(conv, core.RoleEmployee, "x:u", "1", []int64{a.ID}, "")
	if err := s.BindTurn(turn, 1, conv, "x:u", "omp", "sess", ""); err != nil {
		t.Fatal(err)
	}
	for _, id := range []int64{b.ID, c.ID, d.ID} {
		if err := s.Steering(turn, id); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Steered(turn, b.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.Unsteer(d.ID); err != nil { // not taken: a follow-up again
		t.Fatal(err)
	}
	turns, steers := 0, 0
	rec, err := s.RecoverRuns(func(i Interrupted) core.Outbound {
		turns++
		if i.Harness != "omp" || i.Messages != 2 || i.ReplyTo != "1" {
			t.Errorf("interrupted = %+v", i)
		}
		return core.Outbound{Conv: i.Conv, Text: "restarted"}
	}, func(m InboundRow) core.Outbound {
		steers++
		if m.MsgID != "3" || m.TurnID != turn {
			t.Errorf("unconfirmed = %+v", m)
		}
		return core.Outbound{Conv: m.Conv, ReplyTo: m.MsgID, Text: "maybe steered"}
	})
	if err != nil || len(rec.Turns) != 1 || len(rec.Unconfirmed) != 1 || turns != 1 || steers != 1 {
		t.Fatalf("recover: %v %+v %d %d", err, rec, turns, steers)
	}
	if id, clean, _ := s.Session(conv, "x:u", "omp"); id != "sess" || clean {
		t.Fatalf("session after restart = %q clean=%v, want not resumable", id, clean)
	}
	if p, _ := s.Pending(); len(p) != 1 || p[0].MsgID != "4" {
		t.Fatalf("pending after restart = %+v, want only the message never handed over", p)
	}
	fail := func(Interrupted) core.Outbound { t.Fatal("second notice"); return core.Outbound{} }
	if again, _ := s.RecoverRuns(fail, func(InboundRow) core.Outbound { t.Fatal("second notice"); return core.Outbound{} }); len(again.Turns)+len(again.Unconfirmed) != 0 {
		t.Fatal("recovered twice")
	}
	if n, _ := s.Undelivered(); n != 2 {
		t.Fatalf("undelivered = %d, want the two notices", n)
	}
}

func TestOutboundInOrderPerChat(t *testing.T) {
	s := open(t)
	other := core.ConvKey{Interface: "x", Chat: "d"}
	a, _ := s.Enqueue(core.Outbound{Conv: conv, Text: "a1"})
	s.Enqueue(core.Outbound{Conv: conv, Text: "a2"})
	s.Enqueue(core.Outbound{Conv: other, Text: "d1"})
	next := func() string {
		r, ok, err := s.NextOutbound("x")
		if err != nil || !ok {
			t.Fatalf("next: %v %v", ok, err)
		}
		if err := s.Sending(r.ID); err != nil {
			t.Fatal(err)
		}
		return r.Text
	}
	if got := next(); got != "a1" {
		t.Fatalf("first = %s", got)
	}
	// a1 is in flight: a2 must wait, the other chat proceeds.
	if got := next(); got != "d1" {
		t.Fatalf("second = %s, want other chat", got)
	}
	if _, ok, _ := s.NextOutbound("x"); ok {
		t.Fatal("a2 offered while a1 undelivered")
	}
	// A restart returns in-flight replies to the queue (at-least-once).
	if _, err := s.RecoverRuns(func(Interrupted) core.Outbound { return core.Outbound{} }, func(InboundRow) core.Outbound { return core.Outbound{} }); err != nil {
		t.Fatal(err)
	}
	if got := next(); got != "a1" {
		t.Fatalf("after restart = %s, want a1 again", got)
	}
	if err := s.Sent(a); err != nil {
		t.Fatal(err)
	}
	if got := next(); got != "a2" {
		t.Fatalf("after a1 sent = %s", got)
	}
}

func TestAnswerCommandIsAtomic(t *testing.T) {
	s := open(t)
	use := func(id string, h string) error {
		row, _, err := s.AddInbound(msg(id))
		if err != nil {
			t.Fatal(err)
		}
		return s.AnswerCommand(row.ID, conv, CommandEnd{Detail: "use", SetHarness: true, Harness: h, Reply: core.Outbound{Conv: conv, Text: "ok"}})
	}
	if err := use("1", "codex"); err != nil {
		t.Fatal(err)
	}
	if h, _ := s.ChatHarness(conv); h != "codex" {
		t.Fatal(h)
	}
	// A reply that cannot be stored undoes the whole command.
	if _, err := s.db.Exec(`CREATE TRIGGER no_replies BEFORE INSERT ON outbound BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
		t.Fatal(err)
	}
	if err := use("2", ""); err == nil {
		t.Fatal("command recorded without its reply")
	}
	if h, _ := s.ChatHarness(conv); h != "codex" {
		t.Fatalf("harness = %q after a failed command", h)
	}
	if p, _ := s.Pending(); len(p) != 1 || p[0].MsgID != "2" {
		t.Fatalf("pending = %+v, want the unanswered command", p)
	}
	if _, err := s.db.Exec(`DROP TRIGGER no_replies`); err != nil {
		t.Fatal(err)
	}
	p, _ := s.Pending()
	if err := s.AnswerCommand(p[0].ID, conv, CommandEnd{Detail: "use", SetHarness: true, Reply: core.Outbound{Conv: conv, Text: "ok"}}); err != nil {
		t.Fatal(err)
	}
	if h, _ := s.ChatHarness(conv); h != "" {
		t.Fatal(h)
	}
	if n, _ := s.Undelivered(); n != 2 {
		t.Fatalf("undelivered = %d, want both replies", n)
	}
}

func TestPendingKeepsVerifiedCallerAndPrivacy(t *testing.T) {
	path := filepath.Join(t.TempDir(), "h.db")
	// A database from before the email/key step keeps its pending messages.
	all := steps
	steps = all[:2]
	old, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := old.db.Exec(`INSERT INTO inbound(iface,chat,thread,msg_id,platform,user_id,user_name,origin,text,received_at,state) VALUES('x','c','t','old','x','u','','live','hi',0,?)`, InPending); err != nil {
		t.Fatal(err)
	}
	old.Close()
	steps = all
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	in := msg("new")
	in.From = core.Principal{Platform: "slack", ID: "user@example.com", Email: "user@example.com", Team: "T0WORK", KeyID: "key-1"}
	in.Private = true
	if _, _, err := s.AddInbound(in); err != nil {
		t.Fatal(err)
	}
	p, err := s.Pending()
	if err != nil || len(p) != 2 {
		t.Fatalf("pending = %+v, %v", p, err)
	}
	if p[0].From.Email != "" || p[0].From.Team != "" || p[0].From.KeyID != "" || p[0].Private {
		t.Fatalf("old message gained identity: %+v", p[0])
	}
	if p[1].From != in.From || !p[1].Private {
		t.Fatalf("pending = %+v, want from %+v, private", p[1], in.From)
	}
}

func TestNextDueIgnoresRepliesWaitingInTheirChat(t *testing.T) {
	s := open(t)
	first, _ := s.Enqueue(core.Outbound{Conv: conv, Text: "1"})
	if err := s.Sending(first); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Minute)
	if err := s.Retry(first, later, "429"); err != nil {
		t.Fatal(err)
	}
	s.Enqueue(core.Outbound{Conv: conv, Text: "2"}) // due now, but waits for 1
	if _, ok, _ := s.NextOutbound("x"); ok {
		t.Fatal("a reply was offered during its chat's backoff")
	}
	due, ok, err := s.NextDue("x")
	if err != nil || !ok || due.Before(later.Add(-time.Second)) {
		t.Fatalf("next due = %v, %v, %v; want the backoff end %v, not now", due, ok, err, later)
	}
	// While the first is being sent nothing in its chat is due.
	if err := s.Retry(first, time.Now(), "x"); err != nil {
		t.Fatal(err)
	}
	if err := s.Sending(first); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := s.NextDue("x"); ok {
		t.Fatal("a reply waiting behind one in flight counted as due")
	}
}

// Delivery details beyond the text survive the queue.
func TestOutboundKeepsFormatted(t *testing.T) {
	s := open(t)
	if _, err := s.Enqueue(core.Outbound{Conv: conv, Text: "plain"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Enqueue(core.Outbound{Conv: conv, Text: "*rich*", Formatted: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Enqueue(core.Outbound{Conv: conv, Reactions: []core.Reaction{{MsgID: "7", Emoji: "👍"}}, File: &core.File{Path: "/x/1", Name: "a.png", MIME: "image/png"}}); err != nil {
		t.Fatal(err)
	}
	for i, want := range []bool{false, true, false} {
		r, ok, err := s.NextOutbound(conv.Interface)
		if err != nil || !ok || r.Formatted != want || (i == 2) != (len(r.Reactions) == 1 && r.Reactions[0] == core.Reaction{MsgID: "7", Emoji: "👍"}) || (i == 2) != (r.File != nil && *r.File == core.File{Path: "/x/1", Name: "a.png", MIME: "image/png"}) {
			t.Fatalf("next = %+v %v %v, want formatted %v", r, ok, err, want)
		}
		if err := s.Sent(r.ID); err != nil {
			t.Fatal(err)
		}
	}
}

// What an interface adds beyond the text survives a restart with the
// message.
func TestPendingKeepsContext(t *testing.T) {
	s := open(t)
	in := msg("1")
	in.Context = "[reply context]\npreview"
	in.Group = "album-1"
	if _, _, err := s.AddInbound(in); err != nil {
		t.Fatal(err)
	}
	p, err := s.Pending()
	if err != nil || len(p) != 1 || p[0].Context != in.Context || p[0].Group != in.Group {
		t.Fatalf("pending = %+v, %v", p, err)
	}
}

// A conversation keeps its newest AmbientKeep context messages, each once;
// other conversations, forum topics included, are separate.
func TestAmbient(t *testing.T) {
	s := open(t)
	topic := core.ConvKey{Interface: conv.Interface, Chat: conv.Chat, Thread: "7"}
	add := func(c core.ConvKey, id string) {
		t.Helper()
		if err := s.AddAmbient(Ambient{Conv: c, MsgID: id, At: time.UnixMilli(1000), Who: "fake:x", Text: "t" + id}); err != nil {
			t.Fatal(err)
		}
	}
	for i := 1; i <= AmbientKeep+5; i++ {
		add(conv, strconv.Itoa(i))
	}
	add(conv, "3000")
	add(conv, "3000")
	add(topic, "t1")
	got, err := s.RecentAmbient(conv, []string{"3000", "1004"}, 3)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, a := range got {
		ids = append(ids, a.MsgID)
	}
	if !slices.Equal(ids, []string{"1002", "1003", "1005"}) || got[0].Text != "t1002" || got[0].Who != "fake:x" || !got[0].At.Equal(time.UnixMilli(1000)) {
		t.Fatalf("recent %v %+v", ids, got)
	}
	var n int
	if err := s.db.QueryRow(`SELECT count(*) FROM ambient WHERE thread=?`, conv.Thread).Scan(&n); err != nil || n != AmbientKeep {
		t.Fatalf("kept %d, %v", n, err)
	}
	if all, _ := s.RecentAmbient(conv, nil, 2*AmbientKeep); len(all) != AmbientKeep || all[0].MsgID != "7" {
		t.Fatalf("oldest kept %+v", all[0])
	}
	if got, _ := s.RecentAmbient(topic, nil, 40); len(got) != 1 || got[0].MsgID != "t1" {
		t.Fatalf("topic %+v", got)
	}
}

func TestFirstMessage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "h.db")
	// Populate the actual schema from before the callers migration.
	if err := CreateAtSchema(path, 8); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	old := core.Principal{Platform: "x", ID: "old"}
	in := msg("1")
	in.From = old
	_, _, err = addInbound(db, in, time.Now(), "")
	db.Close()
	if err != nil {
		t.Fatal(err)
	}
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	newcomer := core.Principal{Platform: "x", ID: "new"}
	for _, c := range []struct {
		p     core.Principal
		first bool
	}{{old, false}, {newcomer, true}, {newcomer, false}, {core.Principal{Platform: "y", ID: "new"}, true}} {
		if first, err := s.FirstMessage(c.p); err != nil || first != c.first {
			t.Fatalf("%s: first %v, %v", c.p.Key(), first, err)
		}
	}
}

func TestInboundOAuthActorInstallationRoundTrip(t *testing.T) {
	s := open(t)
	in := msg("oauth")
	in.MCPControl = true
	in.SlackReadVerified = true
	in.OAuthActor = "sl_user_U1"
	in.OAuthInstallation = "sl_user_B1"
	if _, _, err := s.AddInbound(in); err != nil {
		t.Fatal(err)
	}
	rows, err := s.Pending()
	if err != nil || len(rows) != 1 || !rows[0].MCPControl || !rows[0].SlackReadVerified || rows[0].OAuthActor != in.OAuthActor || rows[0].OAuthInstallation != in.OAuthInstallation {
		t.Fatal(rows, err)
	}
}

// The owner-tag admission survives restart on both queues; nothing else carries it.
func TestSlackOwnerTagRoundTrip(t *testing.T) {
	s := open(t)
	in := msg("tagged")
	in.SlackOwnerTag = true
	if _, _, err := s.AddInbound(in); err != nil {
		t.Fatal(err)
	}
	rows, err := s.Pending()
	if err != nil || len(rows) != 1 || !rows[0].SlackOwnerTag {
		t.Fatal(rows, err)
	}
	conv := core.ConvKey{Interface: "slack", Chat: "G9", Thread: "1.1"}
	if _, err := s.Enqueue(core.Outbound{Conv: conv, ReplyTo: "1.1", Text: "tagged", SlackOwnerTag: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Enqueue(core.Outbound{Conv: core.ConvKey{Interface: "slack", Chat: "G8"}, Text: "plain"}); err != nil {
		t.Fatal(err)
	}
	for _, want := range []bool{true, false} {
		row, ok, err := s.NextOutbound("slack")
		if err != nil || !ok || row.SlackOwnerTag != want {
			t.Fatalf("want tag %t: %+v %v", want, row, err)
		}
		if err := s.Sent(row.ID); err != nil {
			t.Fatal(err)
		}
	}
}

func TestEarlierSessionCallerAndRecency(t *testing.T) {
	s := open(t)
	put := func(k core.ConvKey, who, h, id string, at int) {
		t.Helper()
		_, err := s.db.Exec(`INSERT INTO sessions(iface,chat,thread,principal,harness,native_id,clean,updated_at) VALUES(?,?,?,?,?,?,1,?)`, k.Interface, k.Chat, k.Thread, who, h, id, at)
		if err != nil {
			t.Fatal(err)
		}
	}
	put(conv, "x:u", "claude", "old", 1)
	put(conv, "x:u", "codex", "new", 2)
	put(conv, "x:other", "pi", "foreign", 10)
	other := conv
	other.Thread = "other"
	put(other, "x:u", "omp", "foreign", 20)
	for _, tt := range []struct {
		chosen string
		resume bool
		want   string
	}{{"pi", false, "new"}, {"claude", true, "new"}, {"codex", true, ""}} {
		_, id, err := s.EarlierSession(conv, "x:u", tt.chosen, tt.resume)
		if err != nil || id != tt.want {
			t.Fatalf("%+v: %q %v", tt, id, err)
		}
	}
	tx, err := s.db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	if err = forgetSessions(tx, conv, "x:u"); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, id, err := s.EarlierSession(conv, "x:u", "pi", false); err != nil || id != "" {
		t.Fatalf("reset: %q %v", id, err)
	}
}

func TestTurnReplyAndJobActivationAtomic(t *testing.T) {
	for _, fail := range []string{"none", "reply", "activation"} {
		t.Run(fail, func(t *testing.T) {
			s := open(t)
			in, _, _ := s.AddInbound(msg("atomic"))
			turn, err := s.StartTurn(conv, core.RoleOwner, "x:u", "atomic", []int64{in.ID}, "")
			if err != nil {
				t.Fatal(err)
			}
			draft := Job{ID: "jatomic", Name: "atomic", Kind: "agent", Creator: in.From, CreatedIn: conv, State: JobDraft, Def: "{}"}
			set := Set{"state": JobActive}
			if fail == "activation" {
				set["invalid_column"] = true
			}
			if fail == "reply" {
				if _, err := s.db.Exec(`CREATE TRIGGER reject_reply BEFORE INSERT ON outbound BEGIN SELECT RAISE(ABORT,'test'); END`); err != nil {
					t.Fatal(err)
				}
			}
			_, err = s.EndTurn(turn, 1, conv, "x:u", TurnEnd{State: TurnDone, ItemState: InDone, Draft: &draft, Job: &JobChange{Confirm: &draft, Set: set}, Reply: &core.Outbound{Conv: conv, Text: "active"}})
			if (err != nil) != (fail != "none") {
				t.Fatalf("error: %v", err)
			}
			j, ok, _ := s.Job(draft.ID)
			n, _ := s.Undelivered()
			if fail == "none" {
				if !ok || j.State != JobActive || n != 1 {
					t.Fatalf("job=%+v ok=%v replies=%d", j, ok, n)
				}
			} else if ok || n != 0 {
				t.Fatalf("partial commit job=%+v replies=%d", j, n)
			}
		})
	}
}

// The policy hash follows its native session: kept for the same session,
// set for a launch that carries one, cleared for another session with none
// known, and restored with the previous binding when a launch fails.
func TestSessionPolicyFollowsBinding(t *testing.T) {
	s := open(t)
	a, _, _ := s.AddInbound(msg("1"))
	turn, _ := s.StartTurn(conv, core.RoleOwner, "x:u", "1", []int64{a.ID}, "")
	policy := func() string {
		p, err := s.SessionPolicy(conv, "x:u", "codex")
		if err != nil {
			t.Fatal(err)
		}
		return p
	}
	if err := s.LaunchTurn(turn, 1, conv, "x:u", "codex", "", "h1"); err != nil {
		t.Fatal(err)
	}
	if err := s.BindTurn(turn, 1, conv, "x:u", "codex", "thread-a", "h1"); err != nil || policy() != "h1" {
		t.Fatal(err, policy())
	}
	// The turn's end keeps the hash of the same session.
	if _, err := s.EndTurn(turn, 1, conv, "x:u", TurnEnd{State: TurnDone, ItemState: InDone, Harness: "codex", Session: "thread-a", Clean: true}); err != nil || policy() != "h1" {
		t.Fatal(err, policy())
	}
	b, _, _ := s.AddInbound(msg("2"))
	turn, _ = s.StartTurn(conv, core.RoleOwner, "x:u", "2", []int64{b.ID}, "")
	// A fresh launch under a new policy fails before ready: the previous
	// binding comes back with its own hash.
	if err := s.LaunchTurn(turn, 1, conv, "x:u", "codex", "", "h2"); err != nil || policy() != "h2" {
		t.Fatal(err, policy())
	}
	if err := s.UnbindTurn(turn, 1, conv, "x:u", "codex", "thread-a", true, "h1", ""); err != nil || policy() != "h1" {
		t.Fatal(err, policy())
	}
	// Another session ending with no hash known is unknown, never inherited.
	if _, err := s.EndTurn(turn, 1, conv, "x:u", TurnEnd{State: TurnDone, ItemState: InDone, Harness: "codex", Session: "thread-b", Clean: true}); err != nil || policy() != "" {
		t.Fatal(err, policy())
	}
}

// A restart notice answers the cut-off turn's message with that message's
// stored owner-tag admission, for live turns and detached background work.
func TestRecoverRunsCarriesSlackOwnerTag(t *testing.T) {
	s := open(t)
	tagged := msg("tagged")
	tagged.SlackOwnerTag = true
	row, _, err := s.AddInbound(tagged)
	if err != nil {
		t.Fatal(err)
	}
	plain, _, err := s.AddInbound(msg("plain"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartTurn(conv, core.RoleEmployee, "x:u", "tagged", []int64{row.ID}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartTurn(conv, core.RoleEmployee, "x:u", "plain", []int64{plain.ID}, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartContinuation(conv, core.RoleEmployee, "x:u", "tagged", "codex", "s1"); err != nil {
		t.Fatal(err)
	}
	notice := func(t Interrupted) core.Outbound {
		return core.Outbound{Conv: t.Conv, ReplyTo: t.ReplyTo, SlackOwnerTag: t.SlackOwnerTag, Text: "restarted"}
	}
	rec, err := s.RecoverRuns(notice, nil)
	if err != nil || len(rec.Turns) != 3 {
		t.Fatalf("%+v %v", rec, err)
	}
	for _, it := range rec.Turns {
		if it.SlackOwnerTag != (it.ReplyTo == "tagged") {
			t.Fatalf("turn %d (reply to %q, %d messages): tag %t", it.Turn, it.ReplyTo, it.Messages, it.SlackOwnerTag)
		}
	}
	got := map[bool]int{}
	for {
		out, ok, err := s.NextOutbound(conv.Interface)
		if err != nil {
			t.Fatal(err)
		}
		if !ok {
			break
		}
		if out.SlackOwnerTag != (out.ReplyTo == "tagged") {
			t.Fatalf("notice tag wrong: %+v", out)
		}
		got[out.SlackOwnerTag]++
		if err := s.Sent(out.ID); err != nil {
			t.Fatal(err)
		}
	}
	if got[true] != 2 || got[false] != 1 {
		t.Fatalf("notices: %v", got)
	}
}
