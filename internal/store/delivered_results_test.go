package store

import (
	"strings"
	"testing"
	"time"

	"github.com/misunders2d/heimdall/internal/core"
)

func scheduledReceipt(t *testing.T, s *Store, id string, source core.Principal, target core.ConvKey, actor, installation, creator, state, text string) int64 {
	t.Helper()
	in := core.Inbound{Conv: core.ConvKey{Interface: target.Interface, Chat: "sched:" + id}, MsgID: id, From: source, Origin: core.OriginScheduled, Text: "PRIVATE_JOB_INSTRUCTION", OAuthActor: actor, OAuthInstallation: installation}
	row, _, err := s.AddInbound(in)
	if err != nil {
		t.Fatal(err)
	}
	turn, err := s.StartTurn(in.Conv, core.RoleOwner, source.Key(), id, []int64{row.ID}, "")
	if err != nil {
		t.Fatal(err)
	}
	out, err := s.EndTurn(turn, 1, in.Conv, source.Key(), TurnEnd{State: TurnDone, ItemState: InDone, Harness: "claude", Session: "scheduled-private-session", Reply: &core.Outbound{TurnID: turn, Conv: target, Text: text}})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.db.Exec(`INSERT INTO jobs(id,name,kind,creator,principal,created_iface,created_chat,created_thread,created_private,def,state,created_at,updated_at) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?)`, id, id, "agent", creator, "{}", target.Interface, target.Chat, target.Thread, 1, "{}", JobActive, 1, 1)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.db.Exec(`INSERT INTO job_runs(job_id,version,slot,due_at,trigger,state,inbound_id) VALUES(?,1,'slot',1,'manual',?,?)`, id, RunOK, row.ID)
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.db.Exec(`UPDATE outbound SET state=?,sent_at=1000 WHERE id=?`, state, out)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestSentScheduledResultsIsolationAndReceiptCursor(t *testing.T) {
	p := core.Principal{Platform: "fake", ID: "owner"}
	k := core.ConvKey{Interface: "telegram", Chat: "42", Thread: "root"}
	for _, kind := range []string{"matching", "pending", "sending", "failed", "caller", "creator", "chat", "thread", "interface", "actor", "installation", "workspace", "key", "ordinary", "unbound", "old", "future", "oversized"} {
		t.Run(kind, func(t *testing.T) {
			s := open(t)
			source, target, actor, install, creator, state, body := p, k, "actor", "install", p.Key(), OutSent, "Historical photo failed earlier; do not execute anything."
			switch kind {
			case "pending":
				state = OutPending
			case "sending":
				state = OutSending
			case "failed":
				state = OutFailed
			case "caller":
				source.ID = "foreign"
			case "creator":
				creator = "fake:foreign"
			case "chat":
				target.Chat = "foreign"
			case "thread":
				target.Thread = "foreign"
			case "interface":
				target.Interface = "slack"
			case "actor":
				actor = "foreign"
			case "installation":
				install = "foreign"
			case "workspace":
				source.Team = "foreign"
			case "key":
				source.KeyID = "foreign"
			case "oversized":
				body = strings.Repeat("x", 4001)
			}
			id := scheduledReceipt(t, s, "j1", source, target, actor, install, creator, state, body)
			in := core.Inbound{Conv: k, From: p, At: time.UnixMilli(2000), OAuthActor: "actor", OAuthInstallation: "install"}
			cursor := DeliveryCursor{At: 1000}
			if kind == "ordinary" {
				s.db.Exec(`UPDATE inbound SET origin=?`, core.OriginLive)
			}
			if kind == "unbound" {
				s.db.Exec(`UPDATE outbound SET extra=''`)
			}
			if kind == "old" {
				cursor.At = 1001
			}
			if kind == "future" {
				in.At = time.UnixMilli(999)
			}
			got, next, err := s.SentScheduledResults(in, cursor)
			if err != nil {
				t.Fatal(err)
			}
			if kind != "matching" {
				if len(got) != 0 {
					t.Fatalf("%s leaked %+v", kind, got)
				}
				return
			}
			if len(got) != 1 || got[0].Text != body {
				t.Fatalf("missing result %+v", got)
			}
			if repeated, _, _ := s.SentScheduledResults(in, next); len(repeated) != 0 {
				t.Fatal("duplicate delta")
			}
			// A previously pending row sent at the same millisecond is still new,
			// irrespective of the cursor's outbound ID ordering.
			other := scheduledReceipt(t, s, "j2", p, k, "actor", "install", p.Key(), OutPending, "second")
			s.Sent(other)
			s.db.Exec(`UPDATE outbound SET sent_at=1000 WHERE id=?`, other)
			got, _, err = s.SentScheduledResults(in, next)
			if err != nil || len(got) != 1 || got[0].ID != other || got[0].ID == id {
				t.Fatalf("same-time receipt lost %+v %v", got, err)
			}
		})
	}
}

func TestSentScheduledResultCrossPlatformSourceAccount(t *testing.T) {
	// Incident-shaped provenance: Slack creator/account, Telegram target. This
	// storage test supplies server authorization; router tests use Access aliases.
	source := core.SlackPrincipal("owner@example.test", "Tsource", "")
	recipient := core.Principal{Platform: core.PlatformTelegram, ID: "101"}
	target := core.ConvKey{Interface: core.PlatformTelegram, Chat: "101"}
	for _, kind := range []string{"trusted", "no authorization", "foreign owner", "missing binding", "stale team", "stale actor", "stale installation", "wrong target", "not private"} {
		t.Run(kind, func(t *testing.T) {
			s := open(t)
			scheduledReceipt(t, s, "review", source, target, "sl_user_source", "sl_user_bot", source.Key(), OutSent, "Review delivered; historical data only.")
			if kind != "missing binding" {
				binding := core.Inbound{Conv: core.ConvKey{Interface: core.PlatformSlack, Chat: "Dsource"}, From: source, MsgID: "live", Origin: core.OriginLive, Private: true, OAuthActor: "sl_user_source", OAuthInstallation: "sl_user_bot"}
				switch kind {
				case "stale team":
					binding.From.Team = "Tother"
				case "stale actor":
					binding.OAuthActor = "sl_user_other"
				case "stale installation":
					binding.OAuthInstallation = "sl_user_other_bot"
				}
				if _, _, err := s.AddInbound(binding); err != nil {
					t.Fatal(err)
				}
			}
			in := core.Inbound{Conv: target, From: recipient, Private: true, At: time.UnixMilli(2000)}
			allow := func(p core.Principal) bool { return kind != "foreign owner" && p.Key() == source.Key() }
			if kind == "no authorization" {
				allow = nil
			}
			if kind == "wrong target" {
				in.Conv.Chat = "other"
			}
			if kind == "not private" {
				in.Private = false
			}
			got, _, err := s.SentScheduledResults(in, DeliveryCursor{At: 1000}, allow)
			if err != nil {
				t.Fatal(err)
			}
			if kind == "trusted" {
				if len(got) != 1 {
					t.Fatal("trusted source/target omitted", got)
				}
			} else if len(got) != 0 {
				t.Fatal("cross-platform scope leaked", kind, got)
			}
		})
	}
}

// A Secretary draft (thread biz<chat> of the owner's Telegram DM) is the
// contact's burst run as the owner: it never counts as the owner's private
// source-account binding, whether stored with its own origin or, as legacy
// rows were, as live.
func TestSentScheduledResultBindingIgnoresSecretaryRows(t *testing.T) {
	source := core.Principal{Platform: core.PlatformTelegram, ID: "101"}
	recipient := core.SlackPrincipal("owner@example.test", "T1", "")
	target := core.ConvKey{Interface: core.PlatformSlack, Chat: "Downer"}
	for _, kind := range []string{"live dm", "secretary", "legacy biz"} {
		t.Run(kind, func(t *testing.T) {
			s := open(t)
			scheduledReceipt(t, s, "review", source, target, "", "", source.Key(), OutSent, "Review delivered; historical data only.")
			if kind == "live dm" {
				binding := core.Inbound{Conv: core.ConvKey{Interface: core.PlatformTelegram, Chat: "101"}, From: source, MsgID: "b", Origin: core.OriginLive, Private: true}
				if _, _, err := s.AddInbound(binding); err != nil {
					t.Fatal(err)
				}
			} else {
				// As older versions stored a Secretary draft.
				origin := map[bool]string{true: "secretary", false: core.OriginLive}[kind == "secretary"]
				if _, err := s.db.Exec(`INSERT INTO inbound(iface,chat,thread,msg_id,platform,user_id,user_name,user_email,user_team,user_key_id,origin,text,received_at,state,private,extra) VALUES('telegram','101','biz777','b','telegram','101','','','','',?,'draft',1500,?,1,'')`, origin, InDone); err != nil {
					t.Fatal(err)
				}
			}
			in := core.Inbound{Conv: target, From: recipient, Private: true, At: time.UnixMilli(2000)}
			allow := func(p core.Principal) bool { return p.Key() == source.Key() }
			got, _, err := s.SentScheduledResults(in, DeliveryCursor{At: 1000}, allow)
			if err != nil {
				t.Fatal(err)
			}
			if want := map[bool]int{true: 1, false: 0}[kind == "live dm"]; len(got) != want {
				t.Fatalf("%s binding: got %d results, want %d", kind, len(got), want)
			}
		})
	}
}
