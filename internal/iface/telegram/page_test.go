package telegram

import (
	"context"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	osuser "os/user"
	"path/filepath"
	"strings"
	"testing"

	"github.com/misunders2d/heimdall/internal/core"
	"github.com/misunders2d/heimdall/internal/fakeharness"
	"github.com/misunders2d/heimdall/internal/harness"
	"github.com/misunders2d/heimdall/internal/router"
	"github.com/misunders2d/heimdall/internal/store"
)

// A request from the owner's page has no Telegram message. Its copy, its
// progress and its answer still reach the chat, as no reply to anything, and
// nothing about it fails or is announced as failed.
func TestPageRequestInTelegram(t *testing.T) {
	bin, state := fakeharness.Install(t, "omp")
	u, err := osuser.Current()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("MEMENTO_PROCESSING", "")
	st, err := store.Open(filepath.Join(t.TempDir(), "h.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	api := newFakeAPI(t)
	var logs, routerLogs syncBuffer
	tg := newIface(t, api.srv.URL, botName, &logs)
	r := router.New(router.Options{EmployeeHarnesses: []string{"omp"},
		Access:      core.Access{Mode: core.ModeCorporate, Owners: map[string]bool{"telegram:42": true}},
		Order:       []string{"omp"},
		MaxParallel: 2,
		Accounts:    sameUser{harness.Accounts{RunAs: map[core.Role]core.RunAs{core.RoleOwner: {User: u.Username, Path: bin}}}},
		Log:         log.New(&routerLogs, "", 0),
	}, st, tg)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- r.Run(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()

	dir, err := os.MkdirTemp("", "page") // short: a socket path has a limit
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	daemon, err := net.Listen("unix", filepath.Join(dir, "d.sock")) // this process is "tailscaled"
	if err != nil {
		t.Fatal(err)
	}
	defer daemon.Close()
	page, err := r.ListenPage(ctx, router.PageOptions{Dir: filepath.Join(dir, "p"), Origin: "https://hub.example", Login: "owner@example.test", Owner: "telegram:42", Tailscaled: daemon.Addr().String()})
	if err != nil {
		t.Fatal(err)
	}
	post := func(text string) (int, string) {
		c := http.Client{Transport: &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", page.Addr().String())
		}}}
		req, _ := http.NewRequest(http.MethodPost, "http://localhost/", strings.NewReader(`{"id":"0123456789abcdef","text":"`+text+`"}`))
		for k, v := range map[string]string{"Tailscale-User-Login": "owner@example.test", "X-Forwarded-For": "100.64.0.9", "X-Forwarded-Host": "hub.example",
			"Origin": "https://hub.example", "Sec-Fetch-Site": "same-origin", "Content-Type": "application/json"} {
			req.Header.Set(k, v)
		}
		res, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}

	api.push(upd(1, msg(101, 42, "private", 42, "hello from the chat")))
	eventually(t, "the chat's reply", func() bool { return len(api.sentBodies()) == 1 })
	actions := func() int { api.mu.Lock(); defer api.mu.Unlock(); return len(api.actions) }
	typed := actions()
	if code, body := post("hello from the page"); code != 200 || !strings.Contains(body, `"received"`) {
		t.Fatalf("%d %s", code, body)
	}
	eventually(t, "the copy and the answer", func() bool { return len(api.sentBodies()) == 3 })
	var copied, answered bool
	for _, b := range api.sentBodies()[1:] {
		text, _ := b["text"].(string)
		if b["chat_id"] != float64(42) || b["reply_parameters"] != nil {
			t.Fatalf("sent %v", b)
		}
		copied = copied || text == "From your command center:\n\nhello from the page"
		answered = answered || strings.Contains(text, `last="hello from the page"`) && strings.Contains(text, "role owner")
	}
	if !copied || !answered {
		t.Fatalf("copy %t, answer %t: %v", copied, answered, api.sentBodies())
	}
	if actions() == typed {
		t.Fatal("no typing mark while it worked")
	}
	if api.called("setMessageReaction") {
		t.Fatal("a reaction to a message that does not exist")
	}
	in := fakeharness.Inputs(state)
	if last := in[len(in)-1]; strings.Contains(last.Text+last.Context, "[react ref: ") {
		t.Fatalf("offered a reaction: %+v", last)
	}
	if n, err := st.Undelivered(); err != nil || n != 0 {
		t.Fatalf("%d undelivered, %v", n, err)
	}
	for _, l := range []string{logs.String(), routerLogs.String()} {
		if strings.Contains(l, "hello from") || strings.Contains(l, "failed") {
			t.Fatalf("log: %s", l)
		}
	}
}
