package router

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/misunders2d/heimdall/internal/core"
	"github.com/misunders2d/heimdall/internal/store"
)

// retryIface is the fake interface with a real transport's contract: a
// message accept refuses is offered again, never dropped.
type retryIface struct{ namedFakeIface }

func (f retryIface) Run(ctx context.Context, accept func(context.Context, core.Inbound) error) error {
	for {
		select {
		case <-ctx.Done():
			return nil
		case in := <-f.in:
			for accept(ctx, in) != nil {
				select {
				case <-ctx.Done():
					return nil
				case <-time.After(20 * time.Millisecond):
				}
			}
		}
	}
}

// accessEnv is a router whose callers are decided by Pi access files in
// dir, on a telegram-named interface that retries refused messages. The
// owner is telegram:42 (ADMIN_USER_IDS).
func accessEnv(t *testing.T, h string, parallel int) (*env, func(white string)) {
	t.Helper()
	e := setup(t, core.ModeCorporate, []string{h}, h)
	e.opt.MaxParallel = parallel
	e.stop()
	stopOnce.Delete(e.st)
	dir := t.TempDir()
	t.Setenv("ADMIN_USER_IDS", "42")
	write := func(white string) {
		for name, data := range map[string]string{"whitelist.json": white, "blacklist.json": `{}`, "admins.json": `{}`, "identities.json": `{}`, "capabilities.json": `{}`} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0600); err != nil {
				t.Fatal(err)
			}
		}
	}
	write(`{"users":[]}`)
	e.opt.Access = core.Access{Mode: core.ModeCorporate, Dir: dir}
	st, err := store.Open(e.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	e.st, e.f = st, newFakeIface()
	ctx, cancel := context.WithCancel(context.Background())
	e.cancel, e.done = cancel, make(chan error, 1)
	r := New(e.opt, st, retryIface{namedFakeIface{e.f, "telegram"}})
	r.accessRetry = 20 * time.Millisecond
	e.r = r
	go func() { e.done <- r.Run(ctx) }()
	t.Cleanup(e.stop)
	return e, write
}

var (
	accessBoss = core.Principal{Platform: core.PlatformTelegram, ID: "42", Name: "boss"}
	accessChat = core.ConvKey{Interface: "telegram", Chat: "42"}
)

// Item 3: an access file broken for a moment never throws a message away.
// At intake the message is not acknowledged (the interface offers it
// again); once stored it is held and checked again; at turn start the turn
// waits. Each runs once the files read again.
func TestMessageWaitsForUnreadableAccessFiles(t *testing.T) {
	t.Run("intake", func(t *testing.T) {
		e, write := accessEnv(t, "omp", 4)
		write(`{"users":[`) // mid-rewrite
		e.sendIn(accessBoss, accessChat, "hello")
		e.noReply(300 * time.Millisecond)
		if p, _ := e.st.Pending(); len(p) != 0 {
			t.Fatalf("stored while unreadable: %+v", p)
		}
		write(`{"users":[]}`)
		want(t, e.reply(), "omp#1", `last="hello"`)
	})
	t.Run("stored", func(t *testing.T) {
		e, write := accessEnv(t, "omp", 4)
		e.sendIn(accessBoss, accessChat, "!status") // the router is serving
		e.reply()
		write(`{"users":[`)
		row, _, err := e.st.AddInbound(core.Inbound{Conv: accessChat, MsgID: "stored", From: accessBoss, Origin: core.OriginLive, Text: "kept", Private: true})
		if err != nil {
			t.Fatal(err)
		}
		e.r.dispatch(row)
		e.noReply(300 * time.Millisecond)
		write(`{"users":[]}`)
		want(t, e.reply(), "omp#1", `last="kept"`)
		if strings.Contains(e.logs.String(), "rejected: caller no longer authorized") {
			t.Fatal("held message was rejected")
		}
	})
	t.Run("turn start", func(t *testing.T) {
		// One turn slot, held by a turn in another chat that ends by itself
		// (AGY answers when its process exits, a second later). The message
		// here is routed while the files read, then its turn starts while
		// they do not.
		e, write := accessEnv(t, "agy", 1)
		other := core.ConvKey{Interface: "telegram", Chat: "-100"}
		e.sendIn(accessBoss, other, "busy LINGER=1")
		time.Sleep(200 * time.Millisecond)
		e.sendIn(accessBoss, accessChat, "second")
		time.Sleep(300 * time.Millisecond)
		write(`{"users":[`)
		// The one slot is busy: this chat is told it waits (item 10).
		if out := e.reply(); out.Conv != accessChat || !strings.HasPrefix(out.Text, "Queued") {
			want(t, out, `last="busy LINGER=1"`)
			want(t, e.reply(), "Queued")
		} else {
			want(t, e.reply(), `last="busy LINGER=1"`)
		}
		eventuallyTrue(t, "turn waits for access", func() bool { return strings.Contains(e.logs.String(), "waits: access files unavailable") })
		e.noReply(200 * time.Millisecond)
		write(`{"users":[]}`)
		out := e.reply()
		want(t, out, `last="second"`)
		if strings.Contains(out.Text, "turn refused") {
			t.Fatalf("turn refused for unreadable files: %q", out.Text)
		}
	})
}

// A stored owner tag was admitted (and its context read) as the owner's: if
// he is demoted before it runs, it is refused, never run as an employee turn.
func TestQueuedOwnerTagRefusedAfterDemotion(t *testing.T) {
	e, write := accessEnv(t, "omp", 4)
	write(`{"users":["42"]}`) // still admitted as an employee once demoted
	e.sendIn(accessBoss, accessChat, "!status")
	e.reply()
	t.Setenv("ADMIN_USER_IDS", "7")
	row, _, err := e.st.AddInbound(core.Inbound{Conv: accessChat, MsgID: "tagged", From: accessBoss, Origin: core.OriginLive, Text: "tagged hello", SlackOwnerTag: true, Context: "read with the owner's token"})
	if err != nil {
		t.Fatal(err)
	}
	e.r.dispatch(row)
	eventuallyTrue(t, "owner tag refused", func() bool {
		o, ok, err := e.st.InboundOutcome(accessChat, "tagged")
		return err == nil && ok && o.State == store.InRejected && o.Detail == "owner tag requires owner role"
	})
	e.noReply(300 * time.Millisecond)
	// The same caller's untagged message still runs, as an employee.
	e.sendIn(accessBoss, accessChat, "plain hello")
	if out := e.reply(); strings.Contains(out.Text, "tagged hello") || out.SlackOwnerTag {
		t.Fatalf("refused tag reached a turn: %+v", out)
	}
	if o, ok, err := e.st.InboundOutcome(accessChat, "tagged"); err != nil || !ok || o.State != store.InRejected {
		t.Fatalf("tagged outcome changed: %+v %v", o, err)
	}
}

// A Slack owner tag carries owner-token context: it must never steer into a
// running employee turn (e.g. after promotion), and steer handoff must recheck
// that the sender still holds the owner role.
func TestOwnerTagSteerRoleBoundaries(t *testing.T) {
	t.Run("promoted owner does not steer employee turn", func(t *testing.T) {
		e, write := accessEnv(t, "omp", 4)
		write(`{"users":["42"]}`)
		t.Setenv("ADMIN_USER_IDS", "7") // starts as employee
		e.sendIn(accessBoss, accessChat, "employee work LINGER=1")
		time.Sleep(250 * time.Millisecond)
		t.Setenv("ADMIN_USER_IDS", "42") // promoted to owner while employee turn runs
		row, _, err := e.st.AddInbound(core.Inbound{Conv: accessChat, MsgID: "promoted-tag", From: accessBoss, Origin: core.OriginLive, Text: "tagged steer", SlackOwnerTag: true, Context: "owner-token-secret"})
		if err != nil {
			t.Fatal(err)
		}
		e.r.dispatch(row)
		first := e.reply()
		if strings.Contains(first.Text, "tagged steer") || strings.Contains(first.Text, "owner-token-secret") || first.SlackOwnerTag {
			t.Fatalf("owner tag steered into running employee turn: %+v", first)
		}
		second := e.reply()
		if !strings.Contains(second.Text, "tagged steer") || !second.SlackOwnerTag {
			t.Fatalf("owner tag did not run as its own owner turn: %+v", second)
		}
	})
	t.Run("demoted owner steer rejected at handoff", func(t *testing.T) {
		e, write := accessEnv(t, "omp", 4)
		write(`{"users":["42"]}`)
		row, _, err := e.st.AddInbound(core.Inbound{Conv: accessChat, MsgID: "demoted-steer", From: accessBoss, Origin: core.OriginLive, Text: "tagged steer", SlackOwnerTag: true, Context: "owner-token-secret"})
		if err != nil {
			t.Fatal(err)
		}
		c := &conv{r: e.r, key: accessChat}
		tr := &turn{id: 1, who: accessBoss.Key(), role: core.RoleOwner, ready: true, steerQ: []item{{row: row, role: core.RoleOwner, text: row.Text}}}
		t.Setenv("ADMIN_USER_IDS", "7") // demoted to employee before steer handoff
		c.steerNext(context.Background(), tr)
		if tr.steering {
			t.Fatal("demoted owner tag was handed off as steer")
		}
		o, ok, err := e.st.InboundOutcome(accessChat, "demoted-steer")
		if err != nil || !ok || o.State != store.InRejected || o.Detail != "owner tag requires owner role" {
			t.Fatalf("want rejected steer outcome, got %+v %v %v", o, ok, err)
		}
	})
}
