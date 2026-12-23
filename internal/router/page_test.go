package router

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/misunders2d/heimdall/internal/core"
	"github.com/misunders2d/heimdall/internal/durable"
	"github.com/misunders2d/heimdall/internal/fakeharness"
	"github.com/misunders2d/heimdall/internal/scheduler"
	"github.com/misunders2d/heimdall/internal/store"
)

const (
	pageOrigin = "https://hub.example.ts.net:9443"
	pageLogin  = "owner@example.test"
)

// pageCall is one request as `tailscale serve` passes it on from the page,
// with headers changed by set ("" removes one; "a\nb" sends it twice).
func pageCall(socket, method string, body []byte, set map[string]string) (int, pageReply) {
	c := http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}}
	req, _ := http.NewRequest(method, "http://localhost/", strings.NewReader(string(body)))
	h := map[string]string{"Tailscale-User-Login": pageLogin, "X-Forwarded-For": "100.64.0.9", "X-Forwarded-Host": "hub.example.ts.net:9443", "Sec-Fetch-Site": "same-origin"}
	if method != http.MethodGet {
		h["Origin"], h["Content-Type"] = pageOrigin, "application/json"
	}
	for k, v := range set {
		h[k] = v
	}
	for k, v := range h {
		for _, one := range strings.Split(v, "\n") {
			if one != "" {
				req.Header.Add(k, one)
			}
		}
	}
	res, err := c.Do(req)
	if err != nil {
		return 0, pageReply{Message: err.Error()}
	}
	defer res.Body.Close()
	var out pageReply
	raw, _ := io.ReadAll(res.Body)
	if json.Unmarshal(raw, &out) != nil {
		out.Message = string(raw)
	}
	return res.StatusCode, out
}

type pageRig struct {
	t      *testing.T
	socket string
}

// listenPage opens r's page as main does. This test process is "tailscaled":
// it listens on the daemon's socket and calls the page.
func listenPage(t *testing.T, r *Router, owner string) pageRig {
	t.Helper()
	dir, err := os.MkdirTemp("", "page") // short: a socket path has a limit
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	d, err := net.Listen("unix", filepath.Join(dir, "tailscaled.sock"))
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := d.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	ctx, cancel := context.WithCancel(context.Background())
	l, err := r.ListenPage(ctx, PageOptions{Dir: filepath.Join(dir, "p"), Origin: pageOrigin, Login: pageLogin, Owner: owner, Tailscaled: d.Addr().String()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cancel(); l.Close(); d.Close() })
	return pageRig{t, l.Addr().String()}
}

func pageBodyOf(id, text, question string) []byte {
	b, _ := json.Marshal(pageRequest{ID: id, Text: text, Question: question})
	return b
}

func (p pageRig) post(id, text, question string) (int, pageReply) {
	return pageCall(p.socket, http.MethodPost, pageBodyOf(id, text, question), nil)
}

func (p pageRig) want(code int, result, message string, gotCode int, got pageReply) {
	p.t.Helper()
	if gotCode != code || got.Result != result || !strings.Contains(got.Message, message) {
		p.t.Fatalf("got %d %+v, want %d %s %q", gotCode, got, code, result, message)
	}
}

// pageOnly is the page over a store and access files in which bossTG wrote
// to the bot, without anything that runs or delivers.
func pageOnly(t *testing.T) (pageRig, *failoverEnv, *syncBuffer) {
	t.Helper()
	e, logs := newFailover(t, func(core.Outbound) error { return nil }), &syncBuffer{}
	r := New(Options{Access: core.Access{Dir: e.access}, Log: log.New(logs, "", 0)}, e.st, namedFakeIface{newFakeIface(), "telegram"})
	r.readyOnce.Do(func() { close(r.ready) })
	return listenPage(t, r, bossTG.Key()), e, logs
}

// Only the owner's own login, over tailscaled, from the page and from
// another device, gets in; anything else is refused before it is read.
func TestPageRefusesOthers(t *testing.T) {
	p, e, logs := pageOnly(t)
	code, got := pageCall(p.socket, http.MethodGet, nil, nil)
	p.want(200, "ready", "", code, got)
	body := pageBodyOf("0123456789abcdef", "SECRET-WORDS please", "")
	for name, set := range map[string]map[string]string{
		"another login":       {"Tailscale-User-Login": "other@example.test"},
		"no login (tagged)":   {"Tailscale-User-Login": ""},
		"two logins":          {"Tailscale-User-Login": pageLogin + "\n" + pageLogin},
		"funnel":              {"Tailscale-Funnel-Request": "?1"},
		"this machine":        {"X-Forwarded-For": "127.0.0.1"},
		"no client address":   {"X-Forwarded-For": ""},
		"address list":        {"X-Forwarded-For": "100.64.0.9, 100.64.0.8"},
		"another site":        {"Sec-Fetch-Site": "cross-site"},
		"another port's page": {"Sec-Fetch-Site": "same-site"},
		"no browser":          {"Sec-Fetch-Site": ""},
		"another host":        {"X-Forwarded-Host": "hub.example.ts.net"},
		"another origin":      {"Origin": "https://evil.example"},
		"no origin":           {"Origin": ""},
		"a form":              {"Content-Type": "text/plain"},
	} {
		code, got := pageCall(p.socket, http.MethodPost, body, set)
		if code != 403 || got.Result != "denied" {
			t.Errorf("%s: %d %+v", name, code, got)
		}
	}
	if n := count(t, e.db, `SELECT count(*) FROM inbound WHERE msg_id LIKE 'page:%'`); n != 0 {
		t.Fatalf("%d refused requests stored", n)
	}
	if strings.Contains(logs.String(), "SECRET") {
		t.Fatalf("text in the log: %s", logs)
	}
}

// Whoever else can open the socket is not tailscaled, whatever it claims;
// if tailscaled cannot be named, nobody gets in, and the log says why.
func TestPageOnlyFromTailscaled(t *testing.T) {
	p, _, logs := pageOnly(t)
	cmd := osexec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), "FAKE_PAGE_PEER="+p.socket)
	out, err := cmd.CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "403 denied" {
		t.Fatalf("another process: %q %v", out, err)
	}
	if !strings.Contains(logs.String(), fmt.Sprintf("is not tailscaled (pid %d", os.Getpid())) {
		t.Fatalf("log: %s", logs)
	}
	if err := os.Remove(filepath.Join(filepath.Dir(filepath.Dir(p.socket)), "tailscaled.sock")); err != nil {
		t.Fatal(err)
	}
	code, got := pageCall(p.socket, http.MethodGet, nil, nil)
	p.want(403, "denied", "", code, got)
	if !strings.Contains(logs.String(), "tailscaled cannot be identified") {
		t.Fatalf("log: %s", logs)
	}
	for path, mode := range map[string]os.FileMode{p.socket: 0o600, filepath.Dir(p.socket): 0o700} {
		if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != mode {
			t.Fatalf("%s: %v %v", path, fi.Mode(), err)
		}
	}
}

// What only the chat can take is refused with what to do instead, and
// ownership is read when he sends, not when Heimdall started.
func TestPageRefusals(t *testing.T) {
	p, e, _ := pageOnly(t)
	const id = "0123456789abcdef"
	for text, why := range map[string]string{
		" \n":                     "Write something",
		strings.Repeat("я", 4001): "up to 4000 characters",
		"stop":                    "chat command",
		"!work close MEL-1 x":     "chat command",
		"!claude do this":         "chat command",
		"!next do this":           "chat command",
		"/help":                   "chat command",
		"!mcp login x":            "chat command",
		"Yes!":                    "Too short",
		"нет":                     "Too short",
		"details":                 "Too short",
	} {
		code, got := p.post(id, text, "")
		p.want(422, "refused", why, code, got)
	}
	for name, body := range map[string]string{
		"no JSON":       "x",
		"unknown field": `{"id":"` + id + `","text":"x","from":"telegram:2"}`,
		"two values":    `{"id":"` + id + `","text":"x"}{}`,
		"short id":      `{"id":"1","text":"x"}`,
		"huge":          `{"id":"` + id + `","text":"` + strings.Repeat("x", pageBody) + `"}`,
	} {
		if code, got := pageCall(p.socket, http.MethodPost, []byte(body), nil); code != 422 || !strings.Contains(got.Message, "Reload") {
			t.Errorf("%s: %d %+v", name, code, got)
		}
	}
	code, got := pageCall(p.socket, http.MethodPut, pageBodyOf(id, "x", ""), nil)
	p.want(422, "refused", "", code, got)
	// A sign-in code is stored nowhere, in an answer neither.
	const callback = "http://localhost:1455/callback?code=SECRETCODE&state=abc"
	for _, text := range []string{callback, "here it is: " + callback} {
		for _, question := range []string{"", "MEL-1/ask/1/1"} {
			code, got := p.post(id, text, question)
			p.want(422, "refused", "Sign-in links", code, got)
		}
	}
	// No durable tasks here: an answer is unavailable, never "sent".
	code, got = p.post(id, "blue", "MEL-1/ask/1/1")
	p.want(503, "unavailable", "", code, got)

	t.Setenv("ADMIN_USER_IDS", "tg_user_2")
	for _, method := range []string{http.MethodGet, http.MethodPost} {
		code, got := pageCall(p.socket, method, pageBodyOf(id, "do it", ""), nil)
		p.want(503, "unavailable", "", code, got)
	}
	if n := count(t, e.db, `SELECT count(*) FROM inbound WHERE msg_id LIKE 'page:%'`); n != 0 {
		t.Fatalf("%d refused requests stored", n)
	}
	if n := count(t, e.db, `SELECT count(*) FROM outbound`); n != 0 {
		t.Fatalf("%d copies of refused requests", n)
	}
}

// Received means stored. A request that was not stored is not received, and
// shows no copy; one stored just before a crash gets its copy from the
// page's retry, once.
func TestPageReceivedMeansStored(t *testing.T) {
	p, e, _ := pageOnly(t)
	const id, text = "0123456789abcdef", "check the supplier"
	db, err := sql.Open("sqlite", "file:"+e.db)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	exec(t, db, `CREATE TRIGGER full BEFORE INSERT ON inbound BEGIN SELECT RAISE(ABORT,'disk full'); END`)
	code, got := p.post(id, text, "")
	p.want(503, "unavailable", "", code, got)
	if n := count(t, e.db, `SELECT count(*) FROM outbound`); n != 0 {
		t.Fatal("a copy of a request that was not stored")
	}
	exec(t, db, `DROP TRIGGER full`)

	sum := sha256.Sum256([]byte(id + "\x00" + text))
	row := core.Inbound{Conv: core.ConvKey{Interface: "telegram", Chat: "1"}, MsgID: pageMessage + hex.EncodeToString(sum[:16]), From: bossTG, Origin: core.OriginLive, Private: true, Text: text}
	if _, _, err := e.st.AddInbound(row); err != nil { // stored, then the process died
		t.Fatal(err)
	}
	// Without its copy it is not called received; the retry adds the copy.
	exec(t, db, `CREATE TRIGGER full BEFORE INSERT ON outbound BEGIN SELECT RAISE(ABORT,'disk full'); END`)
	code, got = p.post(id, text, "")
	p.want(503, "unfinished", "it will not run twice", code, got)
	exec(t, db, `DROP TRIGGER full`)
	for range 2 {
		code, got = p.post(id, text, "")
		p.want(200, "received", "The answer comes in Telegram", code, got)
	}
	if n := count(t, e.db, `SELECT count(*) FROM inbound WHERE msg_id LIKE 'page:%'`); n != 1 {
		t.Fatalf("%d requests", n)
	}
	if n := count(t, e.db, `SELECT count(*) FROM outbound WHERE chat='1' AND text LIKE 'From your command center:%check the supplier'`); n != 1 {
		t.Fatalf("%d copies", n)
	}
}

// A request is the owner's own message in his private chat: it runs once
// however often it is sent, its answer arrives there, and nothing in the
// turn takes its ID for a message to react to.
func TestPageRequestRunsOnce(t *testing.T) {
	e := setup(t, core.ModeCorporate, []string{"claude"}, "claude")
	e.stop()
	stopOnce.Delete(e.st)
	e.platform, e.opt.Access.Owners = "telegram", map[string]bool{bossTG.Key(): true}
	e.start()
	e.f.react.Store(true)
	p := listenPage(t, e.r, bossTG.Key())
	eventuallyTrue(t, "no private chat yet", func() bool {
		code, got := pageCall(p.socket, http.MethodGet, nil, nil)
		return code == 503 && got.Result == "unavailable" && strings.Contains(e.logs.String(), "no private chat")
	})
	e.put(core.Inbound{Conv: ownerDM, From: bossTG, Private: true, Text: "hello there"})
	want(t, e.reply(), "hello there")

	const id, text = "0123456789abcdef", "PAGE-WORDS check the supplier"
	var wg sync.WaitGroup
	for range 5 {
		wg.Go(func() {
			if code, got := p.post(id, text, ""); code != 200 || got.Result != "received" {
				t.Errorf("%d %+v", code, got)
			}
		})
	}
	wg.Wait()
	var copied, answered int
	for range 2 {
		out := e.reply()
		if out.Conv != ownerDM {
			t.Fatalf("sent to %+v", out.Conv)
		}
		if out.Text == "From your command center:\n\n"+text {
			copied++
		} else if strings.Contains(out.Text, `last="PAGE-WORDS`) {
			answered++
		}
	}
	e.noReply(300 * time.Millisecond)
	if copied != 1 || answered != 1 {
		t.Fatalf("%d copies, %d answers", copied, answered)
	}
	in := fakeharness.Inputs(e.state)
	last := in[len(in)-1]
	if all := last.Text + last.Context; len(in) != 2 || !strings.Contains(all, text) || strings.Contains(all, "[react ref: ") {
		t.Fatalf("%d inputs, last %+v", len(in), last)
	}
	if first := in[0].Text + in[0].Context; !strings.Contains(first, "[react ref: ") {
		t.Fatalf("the chat's own message offers no reaction: %s", first)
	}
	// Other words under the same id are another request.
	code, got := p.post(id, "PAGE-WORDS and another thing", "")
	p.want(200, "received", "", code, got)
	want(t, e.replyIn("1", "last=\"PAGE-WORDS and another"), "another thing")
	if strings.Contains(e.logs.String(), "PAGE-WORDS") || !strings.Contains(e.logs.String(), "owner page: received") {
		t.Fatalf("log:\n%s", e.logs)
	}
}

// An answer reaches the question he saw and no other: not the task's next
// one, not one he answered in the chat, not a closed task's.
func TestPageAnswers(t *testing.T) {
	e := setup(t, core.ModeCorporate, []string{"claude"}, "claude")
	e.stop()
	stopOnce.Delete(e.st)
	e.opt.Access.Owners = map[string]bool{tgBoss.Key(): true}
	e.sched = &scheduler.Config{DefaultTZ: "Europe/Kyiv", MaxConcurrent: 2, PerCreator: 1, GraceRecurring: 2 * time.Hour, GraceOneOff: 24 * time.Hour, PauseAfter: 3, Interfaces: []string{"telegram"}}
	rt, _ := intakeStart(t, e, filepath.Join(t.TempDir(), "durable.db"), filepath.Join(t.TempDir(), "ctl"))
	p := listenPage(t, e.r, tgBoss.Key())
	chat := func(text, replyTo string) {
		e.put(core.Inbound{Conv: ownerDM, From: tgBoss, Text: text, Private: true, ReplyToBot: replyTo})
	}
	// question waits for a question that was not open before.
	question := func(old ...string) (id string) {
		t.Helper()
		eventuallyTrue(t, "a new question", func() bool {
			st, err := rt.State("MEL-700")
			id = st.QuestionID
			return err == nil && st.Phase == durable.PhaseAsking && !strings.Contains(strings.Join(old, " "), id)
		})
		return id
	}
	closed := func(id, text, question, why string) {
		t.Helper()
		code, got := p.post(id, text, question)
		p.want(409, "closed", why, code, got)
	}
	chat("!work add MEL-700 Pick a color "+say("ASK\nBlue or red?"), "")
	e.asked("1", "Blue or red?")
	q1 := question()

	const blue = "aaaaaaaaaaaaaaaa"
	for range 2 { // a retry is the same answer
		code, got := p.post(blue, "PAGE-BLUE, only the lid", q1)
		p.want(200, "received", "passed to MEL-700", code, got)
	}
	e.replyIn("1", "Your answer to MEL-700 from your command center:", "PAGE-BLUE, only the lid")
	second := e.asked("1", "Blue or red?") // every wake asks
	q2 := question(q1)
	if w := wakePrompts(t, e, "MEL-700"); len(w) != 2 || !strings.Contains(w[1], "PAGE-BLUE, only the lid") {
		t.Fatalf("%d wakes: %q", len(w), w)
	}

	// The task has meanwhile asked a new question: it stays open.
	closed("bbbbbbbbbbbbbbbb", "PAGE-LATE", q1, "already answered")
	if st, err := rt.State("MEL-700"); err != nil || st.QuestionID != q2 || st.Phase != durable.PhaseAsking {
		t.Fatalf("%+v %v", st, err)
	}
	// He answered in the chat first.
	chat("green, said in chat", second)
	e.replyIn("1", "Got it, passed to MEL-700.")
	closed("cccccccccccccccc", "PAGE-LATE", q2, "answered")
	e.asked("1", "Blue or red?")
	q3 := question(q1, q2)
	chat("!work close MEL-700 enough", "")
	phase(t, rt, "MEL-700", durable.PhaseClosed)
	closed("dddddddddddddddd", "PAGE-LATE", q3, "closed")
	closed("eeeeeeeeeeeeeeee", "PAGE-LATE", "MEL-999/ask/1/1", "closed")

	if w := wakePrompts(t, e, "MEL-700"); len(w) != 3 || strings.Contains(strings.Join(w, ""), "PAGE-LATE") {
		t.Fatalf("%d wakes: %q", len(w), w)
	}
	if n := count(t, e.dbPath, `SELECT count(*) FROM outbound WHERE text LIKE '%PAGE-LATE%'`); n != 0 {
		t.Fatalf("%d copies of answers that were not taken", n)
	}
	if strings.Contains(e.logs.String(), "PAGE-") {
		t.Fatalf("text in the log:\n%s", e.logs)
	}
}

// A page request keeps the warm process of the chat: it is the same person
// there, by name too (the name is part of what a process was started with).
func TestPageKeepsTheWarmProcess(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "h.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if _, _, err := st.AddInbound(core.Inbound{Conv: ownerDM, MsgID: "1", From: bossTG, Origin: core.OriginLive, Private: true, Text: "x"}); err != nil {
		t.Fatal(err)
	}
	if chats, err := st.PrivateChats(); err != nil || len(chats) != 1 || chats[0].Principal != bossTG {
		t.Fatalf("%+v %v", chats, err)
	}
}
