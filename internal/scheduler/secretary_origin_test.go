package scheduler

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/misunders2d/heimdall/internal/core"
	"github.com/misunders2d/heimdall/internal/store"
)

// legacySecretary marks job as created where an older version's Telegram
// Secretary Mode stored it (a biz<chat> thread or chat), as such rows read.
func (r *rig) legacySecretary(id, column string) {
	r.t.Helper()
	db, err := sql.Open("sqlite", r.dbPath)
	if err != nil {
		r.t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`UPDATE jobs SET `+column+`='biz73' WHERE id=?`, id); err != nil {
		r.t.Fatal(err)
	}
}

// Finding R2-3: Telegram Secretary Mode was removed (owner, 2026-12-06). A
// job an older version created there (a contact's text that ran as the
// owner) never runs and never delivers, to any destination: every launch
// (agent, notify) and every turn start refuses it and pauses the job, and
// a resumed one is refused again. Nothing of the job reaches its target.
func TestLegacySecretaryJobNeverRuns(t *testing.T) {
	for _, tc := range []struct{ name, column, def string }{
		{"agent from biz thread", "created_thread", `{"name":"a","schedule":{"every":"1h"},"to":"tg:-100","prompt":"p"}`},
		{"notify from biz chat", "created_chat", `{"name":"n","kind":"notify","schedule":{"every":"1h"},"to":"tg:-100","text":"ping"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newRig(t)
			id := r.add(asBoss, tc.def)
			r.legacySecretary(id, tc.column)
			for pass := 0; pass < 2; pass++ {
				r.now = r.now.Add(time.Hour)
				r.tick()
				if len(r.rows) != 0 {
					t.Fatalf("pass %d: legacy job's run handed over: %+v", pass, r.rows)
				}
				for _, out := range r.sent() {
					if core.RetiredSecretaryOrigin(out.Conv) {
						t.Fatalf("pass %d: notice addressed to a Secretary conversation %+v", pass, out.Conv)
					}
					if out.Conv == team || strings.Contains(out.Text, "ping") {
						t.Fatalf("pass %d: legacy job delivered to %+v: %q", pass, out.Conv, out.Text)
					}
				}
				if j := r.job(id); j.State != store.JobPaused {
					t.Fatalf("pass %d: legacy job %s (%s)", pass, j.State, j.Reason)
				}
				// The owner resumes it: still refused.
				r.cmd(asBoss, "job resume "+id)
			}
		})
	}
	t.Run("handed over before, refused at turn start", func(t *testing.T) {
		r := newRig(t)
		id := r.add(asBoss, `{"name":"a","schedule":{"every":"1h"},"to":"tg:-100","prompt":"p"}`)
		r.now = r.now.Add(time.Hour)
		r.tick()
		if len(r.rows) != 1 {
			t.Fatalf("run not handed over: %+v", r.runs(id))
		}
		r.legacySecretary(id, "created_thread")
		turn, ok := r.s.Begin(r.rows[0])
		if !ok {
			t.Fatal("run may not begin")
		}
		_, err := r.s.Admit(context.Background(), turn)
		if err == nil || errors.Is(err, ErrTemporary) || errors.Is(err, core.ErrAccessUnavailable) {
			t.Fatalf("legacy job admitted at turn start: %v", err)
		}
		e := r.s.End(Outcome{Turn: turn, Identity: err, Harness: "pi"})
		if e.Reply != nil || e.Run.JobState != store.JobPaused {
			t.Fatalf("legacy job's turn end: reply %+v run %+v", e.Reply, e.Run)
		}
	})
}
