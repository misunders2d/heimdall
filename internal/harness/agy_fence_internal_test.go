package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
)

// fenceInput records each message agy would read; a write of a message
// holding block waits, inside its write, until release.
type fenceInput struct {
	mu      sync.Mutex
	lines   [][]byte
	block   string
	entered chan struct{}
	release chan struct{}
}

func (w *fenceInput) Write(p []byte) (int, error) {
	if w.block != "" && bytes.Contains(p, []byte(w.block)) {
		w.block = ""
		close(w.entered)
		<-w.release
	}
	w.mu.Lock()
	w.lines = append(w.lines, append([]byte(nil), p...))
	w.mu.Unlock()
	return len(p), nil
}
func (w *fenceInput) Close() error { return nil }

func (w *fenceInput) methods() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []string
	for _, l := range w.lines {
		var m struct{ Method string }
		_ = json.Unmarshal(l, &m)
		out = append(out, m.Method)
	}
	return out
}

const fenceConv = "0f1e2d3c-4b5a-6978-8796-a5b4c3d2e1f0"

// A stop while the prompt's bytes are going out (agy may already hold
// them; the write has not returned) still sends session/cancel, after
// the prompt.
func TestAgyCancelFollowsPromptInFlight(t *testing.T) {
	in := &fenceInput{block: `"session/prompt"`, entered: make(chan struct{}), release: make(chan struct{})}
	b := attachAgyBridge(context.Background(), in, t.TempDir(), "hi", nil, fenceConv, true, true)
	b.begin()
	<-in.entered
	b.sendCancel()
	close(in.release)
	b.writes.Wait()
	if got := strings.Join(in.methods(), ","); got != "session/prompt,session/cancel" {
		t.Fatalf("agy read %s", got)
	}
	if b.outcome().unsent {
		t.Fatal("a prompt agy may hold reported unsent")
	}
}

// A stop during the protocol start (one-shot: initialize, then
// session/new) writes no prompt afterwards; the request ends unsent.
func TestAgyStopDuringHandshakeWritesNoPrompt(t *testing.T) {
	in := &fenceInput{}
	b := attachAgyBridge(context.Background(), in, t.TempDir(), "hi", nil, "", false, false)
	b.begin()
	b.mu.Lock()
	initID := b.initID
	b.mu.Unlock()
	_, _ = b.Write([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":{"protocolVersion":1,"agentCapabilities":{}}}`+"\n", initID)))
	b.mu.Lock()
	newID := b.sessionID
	b.mu.Unlock()
	if newID == 0 {
		t.Fatal("session/new not sent")
	}
	b.sendCancel() // session/new is out, its reply not yet in
	_, _ = b.Write([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":{"sessionId":%q}}`+"\n", newID, fenceConv)))
	b.writes.Wait()
	for _, m := range in.methods() {
		if m == "session/prompt" || m == "session/cancel" {
			t.Fatalf("agy read %v after the stop", in.methods())
		}
	}
	if o := b.outcome(); !o.unsent || o.failure != agyStopped {
		t.Fatalf("outcome %+v", o)
	}
}

// A stop before an attached (warm) request's prompt is written fences it
// out: agy never reads it.
func TestAgyStopBeforePromptWriteFencesIt(t *testing.T) {
	in := &fenceInput{}
	b := attachAgyBridge(context.Background(), in, t.TempDir(), "hi", nil, fenceConv, true, true)
	b.sendCancel()
	b.begin()
	b.writes.Wait()
	if got := in.methods(); len(got) != 0 {
		t.Fatalf("agy read %v", got)
	}
	if !b.outcome().unsent {
		t.Fatal("not reported unsent")
	}
}

// A queued handshake write (session/new queued behind initialize) honors the
// stop fence when its write turn arrives and never reaches agy.
func TestAgyStopFencesQueuedHandshakeWrite(t *testing.T) {
	in := &fenceInput{block: `"initialize"`, entered: make(chan struct{}), release: make(chan struct{})}
	b := attachAgyBridge(context.Background(), in, t.TempDir(), "hi", nil, "", false, false)
	b.begin()
	<-in.entered
	b.mu.Lock()
	initID := b.initID
	b.mu.Unlock()
	// Queue session/new behind the still-in-flight initialize write, then stop
	// before initialize returns.
	_, _ = b.Write([]byte(fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"result":{"protocolVersion":1,"agentCapabilities":{}}}`+"\n", initID)))
	b.sendCancel()
	close(in.release)
	b.writes.Wait()
	if got := strings.Join(in.methods(), ","); got != "initialize" {
		t.Fatalf("queued handshake write escaped stop fence: %s", got)
	}
	if o := b.outcome(); !o.unsent || o.failure != agyStopped {
		t.Fatalf("outcome %+v", o)
	}
}
