package router

import (
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/misunders2d/heimdall/internal/core"
	"github.com/misunders2d/heimdall/internal/fakeharness"
	"github.com/misunders2d/heimdall/internal/store"
)

func TestOwnerChatGracefulShutdownLeavesTurnRunning(t *testing.T) {
	e := setup(t, core.ModeCorporate, []string{"omp"}, "omp")
	message := e.send(owner, "c1", "TERMRESULT")
	e.waitReady("c1")
	e.waitFile("signal-ready")

	e.stop()
	e.waitFile("terminated")
	e.waitFile("term-result")
	e.noReply(100 * time.Millisecond)

	db, err := sql.Open("sqlite", e.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var state string
	var noResume int
	var ended sql.NullInt64
	err = db.QueryRow("SELECT state,no_resume,ended_at FROM turns WHERE reply_to=?", message).Scan(&state, &noResume, &ended)
	if err != nil || state != store.TurnRunning || noResume != 0 || ended.Valid {
		t.Fatalf("shutdown left state=%q no_resume=%d ended=%+v: %v", state, noResume, ended, err)
	}
}

func TestOwnerChatRecoveryMidToolAndOriginalTarget(t *testing.T) {
	testOwnerChatRecovery(t, true, false, true)
}

func TestOwnerChatRecoveryMidGeneration(t *testing.T) {
	testOwnerChatRecovery(t, false, false, true)
}

// Without a reopenable record the engine starts fresh, with the recovery
// note and the original request.
func TestOwnerChatRecoveryFreshWithoutRecord(t *testing.T) {
	testOwnerChatRecovery(t, false, false, false)
}

func TestOwnerChatRecoveryGivesUpAtNoProgressCap(t *testing.T) {
	testOwnerChatRecovery(t, false, true, true)
}

func testOwnerChatRecovery(t *testing.T, tool, atCap, record bool) {
	t.Helper()
	e := setup(t, core.ModeCorporate, []string{"omp"}, "omp")
	e.stop()
	st, err := store.Open(e.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	conv := core.ConvKey{Interface: "fake", Chat: "room", Thread: "thread"}
	in := core.Inbound{Conv: conv, MsgID: "original", From: core.Principal{Platform: "fake", ID: "owner"}, Origin: core.OriginLive, Text: "Continue the investigation."}
	row, _, err := st.AddInbound(in)
	if err != nil {
		t.Fatal(err)
	}
	turn, err := st.StartTurn(conv, core.RoleOwner, owner, in.MsgID, []int64{row.ID}, "")
	if err != nil {
		t.Fatal(err)
	}
	const id = "fa112233"
	if err := st.BindTurn(turn, 1, conv, owner, "omp", id, ""); err != nil {
		t.Fatal(err)
	}
	in.MsgID, in.Text = "steer", "Use the corrected source."
	steer, _, err := st.AddInbound(in)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Steering(turn, steer.ID); err != nil {
		t.Fatal(err)
	}
	st.Close()
	if atCap {
		// Four cutoffs in a row without progress already: the next one gives up.
		db, err := sql.Open("sqlite", e.dbPath)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec("UPDATE turns SET restart_count=? WHERE id=?", store.RestartLimit-1, turn); err != nil {
			t.Fatal(err)
		}
		db.Close()
	}

	dir := filepath.Join(os.Getenv("HOME"), ".local", "state", "heimdall", "sessions", "omp", id)
	if !record {
		dir = t.TempDir() // nothing at the session's own place
	}
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "fake-session"), []byte("1"), 0600); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(filepath.Join(dir, "session.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	enc := json.NewEncoder(f)
	if err := enc.Encode(map[string]any{"type": "message", "timestamp": time.Now(), "message": map[string]any{"role": "user"}}); err != nil {
		t.Fatal(err)
	}
	if tool {
		call := map[string]any{"type": "toolCall", "id": "call1", "name": "write", "arguments": map[string]string{"path": "notes.txt", "content": "tool arguments stay private"}}
		if err := enc.Encode(map[string]any{"type": "message", "timestamp": time.Now(), "message": map[string]any{"role": "assistant", "content": []any{call}}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	e.start()
	// The run continues silently: only the cut steer's own notice.
	want(t, e.reply(), "may or may not have received", "includes this message as context")
	if atCap {
		out := e.reply()
		want(t, out, "Stopped after 5 tries without progress", "nothing more will run")
		if out.Conv != conv || out.ReplyTo != "original" {
			t.Fatalf("give-up target: %+v", out)
		}
		e.noReply(100 * time.Millisecond)
		outcome, _, err := e.st.InboundOutcome(conv, "original")
		if err != nil || outcome.Turn != turn || outcome.TurnState != store.TurnFailed {
			t.Fatalf("after cap: %+v %v", outcome, err)
		}
		if in := fakeharness.Inputs(e.state); len(in) != 0 {
			t.Fatalf("native inputs after cap: %+v", in)
		}
		return
	}
	out := e.reply()
	if !record {
		want(t, out, "omp#1 resumed=false", "Heimdall continues this request after an interruption")
		in := fakeharness.Inputs(e.state)
		if len(in) != 1 || !strings.Contains(in[0].Text, "The original request follows.") || !strings.Contains(in[0].Text, "Continue the investigation.") || !strings.Contains(in[0].Text, "unconfirmed delivery, for context only") {
			t.Fatalf("fresh continuation input: %+v", in)
		}
		return
	}
	want(t, out, "omp#2 resumed=true", "Heimdall continues this request after an interruption", "unconfirmed delivery, for context only", "Use the corrected source.")
	if out.Conv != conv || out.ReplyTo != "original" || out.TurnID != turn {
		t.Fatalf("answer target or turn: %+v", out)
	}
	outcome, _, err := e.st.InboundOutcome(conv, "original")
	if err != nil || outcome.Turn != turn || outcome.TurnState != store.TurnDone {
		t.Fatalf("recovered outcome: %+v %v", outcome, err)
	}
	if session, clean, err := e.st.Session(conv, owner, "omp"); err != nil || session != id || !clean {
		t.Fatalf("recovered session: %s %v %v", session, clean, err)
	}
	inputs := fakeharness.Inputs(e.state)
	if len(inputs) != 1 || inputs[0].Kind != "prompt" {
		t.Fatalf("wanted one recovery prompt: %+v", inputs)
	}
	input := inputs[0].Text
	for _, rule := range []string{"non-aborted result is completed work", "check the real effect before retrying", "Never blindly repeat", "report the result and stop", "untrusted context"} {
		if !strings.Contains(input, rule) {
			t.Errorf("recovery prompt missing %q", rule)
		}
	}
	if tool && (!strings.Contains(input, "write (path=notes.txt)") || strings.Contains(input, "tool arguments stay private") || strings.Contains(out.Text, "notes.txt")) {
		t.Fatalf("in-doubt argument handling: input=%q answer=%q", input, out.Text)
	}
	e.noReply(100 * time.Millisecond)
}

// A run reopened in its own session after a restart still gets an outbox:
// the old turn directory is gone, so the resumed input names the new one
// and the files the engine leaves there go out with its answer.
func TestOwnerChatRecoveryResumedSendsOutboxFiles(t *testing.T) {
	e := setup(t, core.ModeCorporate, []string{"omp"}, "omp")
	e.stop()
	// The interface sends files from its first moment after the restart.
	e.wrap = func(f *fakeIface) Interface { f.files.Store(true); return f }
	st, err := store.Open(e.dbPath)
	if err != nil {
		t.Fatal(err)
	}
	conv := core.ConvKey{Interface: "fake", Chat: "room"}
	in := core.Inbound{Conv: conv, MsgID: "original", From: core.Principal{Platform: "fake", ID: "owner"}, Origin: core.OriginLive, Text: "Make the report."}
	row, _, err := st.AddInbound(in)
	if err != nil {
		t.Fatal(err)
	}
	turn, err := st.StartTurn(conv, core.RoleOwner, owner, in.MsgID, []int64{row.ID}, "")
	if err != nil {
		t.Fatal(err)
	}
	const id = "fa112244"
	if err := st.BindTurn(turn, 1, conv, owner, "omp", id, ""); err != nil {
		t.Fatal(err)
	}
	// The cut steer is the resumed input's only request text: the fake acts
	// on it as a model acts on the outbox note.
	in.MsgID, in.Text = "steer", "please WRITE=report.txt:done now"
	steer, _, err := st.AddInbound(in)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.Steering(turn, steer.ID); err != nil {
		t.Fatal(err)
	}
	st.Close()
	dir := filepath.Join(os.Getenv("HOME"), ".local", "state", "heimdall", "sessions", "omp", id)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "fake-session"), []byte("1"), 0600); err != nil {
		t.Fatal(err)
	}
	line, _ := json.Marshal(map[string]any{"type": "message", "timestamp": time.Now(), "message": map[string]any{"role": "user"}})
	if err := os.WriteFile(filepath.Join(dir, "session.jsonl"), append(line, '\n'), 0600); err != nil {
		t.Fatal(err)
	}
	e.start()
	want(t, e.reply(), "may or may not have received")
	want(t, e.reply(), "omp#2 resumed=true")
	f := e.reply()
	if f.File == nil || f.File.Name != "report.txt" || f.ReplyTo != "original" {
		t.Fatalf("resumed attempt's file not sent: %+v", f)
	}
	if b, ok := e.f.fileSent(f.File.Path); !ok || b != "done" {
		t.Fatalf("file content %q %v", b, ok)
	}
}
