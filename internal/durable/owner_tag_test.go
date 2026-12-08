package durable

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

// A commitment added from the owner's admitted Slack bot tag keeps that
// admission on every reply it enqueues (persisted with the commitment, so
// !work retry and restarts keep it too); an untagged one never gets it.
func TestSlackOwnerTagReachesCommitmentReplies(t *testing.T) {
	e := open(t, t.TempDir(), Options{})
	defer e.close()
	tagged := owner
	tagged.MsgID, tagged.SlackOwnerTag = "mtag", true
	if r := e.rt.Command(tagged, "add MEL-31 Tagged"); !strings.Contains(r, "Tracking MEL-31") {
		t.Fatal(r)
	}
	if r := e.cmdAs("mplain", "add MEL-32 Plain"); !strings.Contains(r, "Tracking MEL-32") {
		t.Fatal(r)
	}
	for _, issue := range []string{"MEL-31", "MEL-32"} {
		e.phase(issue, PhaseWorking, 1)
		e.cmdAs("r"+issue, "report "+issue+" done")
		e.phase(issue, PhaseReported, 1)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(e.dir, "heimdall.db")+"?_pragma=busy_timeout(5000)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	seen := map[string]int{}
	rows, err := db.Query(`SELECT text,extra FROM outbound ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var text, extra string
		if err := rows.Scan(&text, &extra); err != nil {
			t.Fatal(err)
		}
		tag := strings.Contains(extra, `"slack_owner_tag":true`)
		switch {
		case strings.Contains(text, "MEL-31"):
			seen["MEL-31"]++
			if !tag {
				t.Fatalf("tagged commitment reply lost the tag: %q %s", text, extra)
			}
		case strings.Contains(text, "MEL-32"):
			seen["MEL-32"]++
			if tag {
				t.Fatalf("untagged commitment reply got the tag: %q %s", text, extra)
			}
		}
	}
	if seen["MEL-31"] == 0 || seen["MEL-32"] == 0 {
		t.Fatalf("replies missing: %v", seen)
	}
}
