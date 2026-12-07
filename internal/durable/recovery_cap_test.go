package durable

import (
	"database/sql"
	"log"
	"path/filepath"
	"strings"
	"testing"

	"github.com/dbos-inc/dbos-transact-golang/dbos"
)

// Commitments survive any number of restarts: no workflow is registered
// with DBOS's default cap of 100 recoveries (dead-lettered past it), and a
// workflow an older version let DBOS dead-letter is named at startup.
func TestNoRecoveryCapAndDeadLetterWarning(t *testing.T) {
	dir := t.TempDir()
	e := open(t, dir, Options{})
	regs := dbos.ListRegisteredWorkflows(e.rt.ctx)
	if len(regs) < 6 {
		t.Fatalf("%d workflows registered", len(regs))
	}
	for _, w := range regs {
		if w.MaxRetries > 0 {
			t.Errorf("workflow %s has a recovery cap of %d", w.Name, w.MaxRetries)
		}
	}
	if _, err := e.rt.Admit(Commitment{Issue: "MEL-DL", Title: "t", Creator: "test:owner", Route: owner.Conv, Resource: defaultRes, Worker: "w"}); err != nil {
		t.Fatal(err)
	}
	e.close()
	db, err := sql.Open("sqlite", filepath.Join(dir, "durable.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE workflow_status SET status=? WHERE workflow_uuid=?`, string(dbos.WorkflowStatusMaxRecoveryAttemptsExceeded), "MEL-DL"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	logs := &lockedLog{}
	e = open(t, dir, Options{Log: log.New(logs, "", 0)})
	defer e.close()
	if got := logs.String(); !strings.Contains(got, "MAX_RECOVERY_ATTEMPTS_EXCEEDED") || !strings.Contains(got, "MEL-DL") {
		t.Fatalf("no dead-letter warning: %q", got)
	}
}
