package router

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/misunders2d/heimdall/internal/core"
	"github.com/misunders2d/heimdall/internal/durable"
	"github.com/misunders2d/heimdall/internal/scheduler"
	"github.com/misunders2d/heimdall/internal/store"
)

// The owner's page (docs/owner-page.md): a root-only Unix socket that only
// tailscaled reaches (`tailscale serve`). It takes two things, a new owner
// request and the answer to an open task question, and nothing else.

// pageMessage starts the message ID of a page request: no platform message,
// so nothing replies or reacts to it.
const pageMessage = "page:"

const (
	pageText = 4000 // characters of one request or answer
	pageBody = 32 << 10
)

// PageOptions configures the owner's page. Who Owner is now, and that they
// are an owner, is read live from the store and the access files.
type PageOptions struct {
	Dir, Origin, Login, Owner string
	// Tailscaled is the daemon's own socket: who listens there is tailscaled.
	Tailscaled string
}

type page struct {
	r   *Router
	ctx context.Context
	opt PageOptions
	mu  sync.Mutex // one request at a time: a double click finds the first one stored
}

type pageRequest struct {
	ID       string `json:"id"`       // the browser's, kept over its retries
	Text     string `json:"text"`     // his own words
	Question string `json:"question"` // the open question it answers; "" for a new request
}

// pageReply: Result is ready, received, refused (his to change), closed (the
// question takes no answer), unfinished (taken, its copy is not), denied or
// unavailable; Message is for him.
type pageReply struct {
	Result  string `json:"result"`
	Message string `json:"message,omitempty"`
}

type pageConn struct{}

// ListenPage serves the owner's page on opt.Dir/send.sock until ctx ends.
func (r *Router) ListenPage(ctx context.Context, opt PageOptions) (net.Listener, error) {
	if opt.Tailscaled == "" {
		opt.Tailscaled = "/run/tailscale/tailscaled.sock"
	}
	l, err := scheduler.ListenPrivate(ctx, opt.Dir, "send.sock", uint32(os.Geteuid()))
	if err != nil {
		return nil, err
	}
	srv := &http.Server{Handler: &page{r: r, ctx: ctx, opt: opt}, ReadTimeout: 10 * time.Second, WriteTimeout: 20 * time.Second, IdleTimeout: time.Minute, MaxHeaderBytes: 16 << 10, ErrorLog: r.log,
		ConnContext: func(ctx context.Context, c net.Conn) context.Context { return context.WithValue(ctx, pageConn{}, c) }}
	go srv.Serve(l)
	return l, nil
}

func (p *page) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	code, reply := http.StatusForbidden, pageReply{Result: "denied", Message: "This page may not send."}
	if err := p.verify(req); err != nil {
		p.r.log.Printf("owner page: refused: %v", err)
	} else {
		code, reply = p.serve(w, req)
		if req.Method != http.MethodGet { // the action and its result, never the text
			p.r.log.Printf("owner page: %s", reply.Result)
		}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(reply)
}

// verify proves the request is tailscaled's, for the owner's login, from
// another device than this one, and sent by the page itself.
func (p *page) verify(req *http.Request) error {
	conn, _ := req.Context().Value(pageConn{}).(*net.UnixConn)
	if err := p.fromTailscaled(conn); err != nil {
		return err
	}
	one := func(name string) string {
		if v := req.Header.Values(name); len(v) == 1 {
			return v[0]
		}
		return ""
	}
	if req.Header.Values("Tailscale-Funnel-Request") != nil || !strings.EqualFold(one("Tailscale-User-Login"), p.opt.Login) {
		return errors.New("not the owner's Tailscale login")
	}
	from, err := netip.ParseAddr(one("X-Forwarded-For"))
	if err != nil {
		return errors.New("no client address")
	}
	own, err := net.InterfaceAddrs()
	if err != nil {
		return errors.New("own addresses unreadable")
	}
	for _, a := range own {
		if n, ok := a.(*net.IPNet); ok && n.IP.Equal(from.AsSlice()) {
			return errors.New("sent from this machine")
		}
	}
	if "https://"+strings.ToLower(one("X-Forwarded-Host")) != p.opt.Origin || one("Sec-Fetch-Site") != "same-origin" {
		return errors.New("not sent by the page")
	}
	if req.Method != http.MethodGet && (one("Origin") != p.opt.Origin || one("Content-Type") != "application/json") {
		return errors.New("not sent by the page")
	}
	return nil
}

// fromTailscaled: the kernel names the same process behind conn and behind
// tailscaled's own socket. That holds over a package upgrade, which replaces
// the binary under the running daemon.
func (p *page) fromTailscaled(conn *net.UnixConn) error {
	if conn == nil {
		return errors.New("no Unix peer")
	}
	peer, err := scheduler.PeerCredentials(conn)
	if err != nil {
		return fmt.Errorf("peer unknown: %w", err)
	}
	d, err := net.DialTimeout("unix", p.opt.Tailscaled, 2*time.Second)
	if err != nil {
		return fmt.Errorf("tailscaled cannot be identified: %w", err)
	}
	defer d.Close()
	daemon, err := scheduler.PeerCredentials(d.(*net.UnixConn))
	if err != nil {
		return fmt.Errorf("tailscaled cannot be identified: %w", err)
	}
	if *peer != *daemon || peer.Pid <= 0 || peer.Uid != uint32(os.Geteuid()) {
		return fmt.Errorf("peer pid %d uid %d is not tailscaled (pid %d uid %d)", peer.Pid, peer.Uid, daemon.Pid, daemon.Uid)
	}
	return nil
}

func (p *page) serve(w http.ResponseWriter, req *http.Request) (int, pageReply) {
	down := func(why string, err error) (int, pageReply) {
		p.r.log.Printf("owner page: %s: %v", why, err)
		return http.StatusServiceUnavailable, pageReply{Result: "unavailable", Message: "Heimdall cannot take this right now."}
	}
	select {
	case <-p.r.ready:
	default:
		return down("not ready", errors.New("still starting"))
	}
	who, err := p.owner()
	if err != nil {
		return down("owner not verified", err)
	}
	if req.Method == http.MethodGet {
		return http.StatusOK, pageReply{Result: "ready"}
	}
	refuse := func(why string) (int, pageReply) {
		return http.StatusUnprocessableEntity, pageReply{Result: "refused", Message: why}
	}
	var in pageRequest
	dec := json.NewDecoder(http.MaxBytesReader(w, req.Body, pageBody))
	dec.DisallowUnknownFields()
	if req.Method != http.MethodPost || dec.Decode(&in) != nil || dec.Decode(new(any)) != io.EOF || !pageID.MatchString(in.ID) || len(in.Question) > 128 {
		return refuse("This page is out of date. Reload it and send again.")
	}
	switch {
	case strings.TrimSpace(in.Text) == "":
		return refuse("Write something first.")
	case utf8.RuneCountInString(in.Text) > pageText:
		return refuse(fmt.Sprintf("That is too long: up to %d characters fit.", pageText))
	case core.RedactMCPCallbacks(in.Text) != in.Text:
		// Its code is never stored or shown to a model, in an answer either.
		return refuse("Sign-in links work only in Telegram. Send it to Bezos there.")
	}
	// The text is part of the key: other words are never taken for a repeat.
	sum := sha256.Sum256([]byte(in.ID + "\x00" + in.Text))
	id := pageMessage + hex.EncodeToString(sum[:16])
	p.mu.Lock()
	defer p.mu.Unlock()
	if in.Question != "" {
		return p.answer(who, in, id, down)
	}
	if why := chatOnly(in.Text); why != "" {
		return refuse(why)
	}
	stored := func() (bool, error) { _, ok, err := p.r.store.InboundOutcome(who.Conv, id); return ok, err }
	ok, err := stored()
	if err == nil && !ok {
		// The caller's ordinary admission, inbox and conversation.
		if err = p.r.accept(p.ctx, core.Inbound{Conv: who.Conv, MsgID: id, From: who.Principal, Origin: core.OriginLive, Private: true, Text: in.Text, At: time.Now()}); err == nil {
			ok, err = stored() // accept also drops messages without an error
		}
	}
	if err != nil || !ok {
		return down("request not stored", err)
	}
	return p.show(who, id, "From your command center:\n\n"+in.Text, "Received. The answer comes in Telegram.")
}

var pageID = regexp.MustCompile(`^[A-Za-z0-9-]{16,64}$`)

// owner is the configured person's own private chat with the bot, if they
// are an owner now.
func (p *page) owner() (store.PrivateChat, error) {
	chats, err := p.r.store.PrivateChats()
	i := slices.IndexFunc(chats, func(c store.PrivateChat) bool { return c.Principal.Key() == p.opt.Owner })
	if err != nil || i < 0 {
		return store.PrivateChat{}, errors.Join(err, errors.New("no private chat with the bot yet"))
	}
	role, _, ok, err := p.r.opt.Access.Check(chats[i].Principal, chats[i].Conv)
	if err == nil && (!ok || role != core.RoleOwner) {
		err = errors.New("not a current owner")
	}
	return chats[i], err
}

// chatOnly says why text is no new request: alone in the chat it would
// control Heimdall or answer a waiting draft.
func chatOnly(text string) string {
	cmd, bare := parseCommand(text), strings.TrimPrefix(strings.TrimSpace(text), "/")
	switch {
	case cmd.Kind != cmdMessage || cmd.Harness != "" || cmd.Next || strings.HasPrefix(bare, "mcp "):
		return "That is a chat command. Send it to Bezos in Telegram, or say here in a sentence what you want."
	case scheduler.IsBareAnswer(text):
		return "Too short to know what it answers. Use the question's own card, reply in Telegram, or write a full sentence here."
	}
	return ""
}

// answer gives in.Question, the one he saw, his words: once, and never
// another question of that task.
func (p *page) answer(who store.PrivateChat, in pageRequest, id string, down func(string, error) (int, pageReply)) (int, pageReply) {
	if p.r.opt.Work == nil {
		return down("answer", errors.New("durable tasks are off"))
	}
	same := func(q core.Principal) bool { return p.r.opt.Access.SamePerson(q, who.Principal) }
	reply, taken, err := p.r.opt.Work.Answer(durable.Caller{Principal: who.Principal, Role: core.RoleOwner, Conv: who.Conv, MsgID: id, Live: true, Private: true, Same: same}, in.Question, id, in.Text)
	if err != nil {
		return down("answer not stored", err)
	}
	issue, _, _ := strings.Cut(in.Question, "/")
	if !taken {
		why := "This question was already answered, so your text was not sent."
		if st, err := p.r.opt.Work.State(issue); err != nil || st.Phase == durable.PhaseClosed {
			why = "This task is closed, so your text was not sent."
		} else if st.QuestionID == in.Question {
			why = "Not sent. This question was just answered, or it is someone else's to answer."
		}
		return http.StatusConflict, pageReply{Result: "closed", Message: why}
	}
	return p.show(who, id, "Your answer to "+issue+" from your command center:\n\n"+in.Text, reply)
}

// show puts a copy of what was taken in his own chat, once per message, so
// nothing can be sent as him unseen, and only then says received. After a
// failure or a crash in between, the page's retry adds it.
func (p *page) show(who store.PrivateChat, id, text, received string) (int, pageReply) {
	if _, err := p.r.store.EnqueueEffect(id, core.Outbound{Conv: who.Conv, Text: p.r.scrub(text), PrivateTo: who.Principal.Key()}); err != nil {
		p.r.log.Printf("owner page: copy not queued: %v", err)
		return http.StatusServiceUnavailable, pageReply{Result: "unfinished", Message: "Heimdall has your text but could not put its copy in Telegram. Send it again; it will not run twice."}
	}
	p.r.wake(who.Conv.Interface)
	return http.StatusOK, pageReply{Result: "received", Message: received}
}
