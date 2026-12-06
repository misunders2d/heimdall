package store

import (
	"path/filepath"
	"testing"

	"github.com/misunders2d/heimdall/internal/core"
)

// Secretary drafts stored before they had their own origin (origin live in a
// Telegram biz thread) are read back as drafts and never count as the
// owner's live private ingress, so private notices keep his real DM.
func TestLegacySecretaryRowsFenced(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "h.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	owner := core.Principal{Platform: core.PlatformTelegram, ID: "42"}
	dm := core.ConvKey{Interface: core.PlatformTelegram, Chat: "42"}
	if _, _, err := s.AddInbound(core.Inbound{Conv: dm, MsgID: "1", From: owner, Origin: core.OriginLive, Text: "hi", Private: true}); err != nil {
		t.Fatal(err)
	}
	// As the old adapter wrote it, after the owner's own DM message.
	if _, err := s.db.Exec(`INSERT INTO inbound(iface,chat,thread,msg_id,platform,user_id,user_name,user_email,user_team,user_key_id,origin,text,received_at,state,private,extra) VALUES('telegram','42','biz73','biz:73:d.1','telegram','42','','','','',?,'draft',1,?,1,'')`, core.OriginLive, InPending); err != nil {
		t.Fatal(err)
	}
	rows, err := s.Pending()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range rows {
		if r.Conv.Thread == "biz73" {
			found = true
			if r.Origin != core.OriginSecretary {
				t.Fatalf("legacy draft origin %q", r.Origin)
			}
		}
	}
	if !found {
		t.Fatal("legacy draft row not read back")
	}
	if k, ok, err := s.PrivateChat(owner); err != nil || !ok || k != dm {
		t.Fatalf("private chat %+v %v %v, want the owner DM", k, ok, err)
	}
	if _, k, err := s.ControlBinding(owner.Key()); err != nil || k != dm {
		t.Fatalf("control binding %+v %v, want the owner DM", k, err)
	}
	biz := core.ConvKey{Interface: core.PlatformTelegram, Chat: "42", Thread: "biz73"}
	if err := s.ControlOrigin(owner, biz, true); err == nil {
		t.Fatal("a secretary thread counted as a live control origin")
	}
	if err := s.OwnerIngress(biz, []string{owner.Key()}); err == nil {
		t.Fatal("a secretary thread counted as owner ingress")
	}
}
