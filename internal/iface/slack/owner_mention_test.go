package slack

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/misunders2d/heimdall/internal/core"
	"github.com/misunders2d/heimdall/internal/fakeharness"
	"github.com/misunders2d/heimdall/internal/harness"
	"github.com/misunders2d/heimdall/internal/router"
	"github.com/misunders2d/heimdall/internal/store"
)

// ownerEnv is a Slack adapter with a verified work-user token. G9 (mpim),
// G8 (private channel), D7 (owner's 1:1 DM with a colleague) and C08
// (answer-watched channel) do not include the bot; C1 does. G7 (private
// channel) and D6 (colleague DM) deny the bot with no_permission. In C5 the
// bot posts once, then is removed. Dbot is the owner's DM with the bot.
type ownerEnv struct {
	s     *Slack
	f     *slackFake
	mu    sync.Mutex
	posts []map[string]any // chat.postMessage through the owner's token
	calls []string         // every API method called with the owner's token
	// completes holds files.completeUploadExternal calls through the owner's token.
	completes []map[string]any
	// usersFail, when set, is the error code the bot's users.info returns.
	usersFail string
}

func (e *ownerEnv) userPosts() []map[string]any {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]map[string]any(nil), e.posts...)
}

func (e *ownerEnv) userCalls() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.calls...)
}

func (e *ownerEnv) userCompletes() []map[string]any {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]map[string]any(nil), e.completes...)
}

// uploaded lists the bodies sent to the upload endpoint, by either token.
func (e *ownerEnv) uploaded() []string {
	e.f.mu.Lock()
	defer e.f.mu.Unlock()
	var bodies []string
	for _, u := range e.f.uploads {
		bodies = append(bodies, u[strings.LastIndex(u, "=")+1:]) // the type may hold "charset="
	}
	return bodies
}

// ownerFile is a reply row carrying report.txt.
func ownerFile(t *testing.T, chat, body string) core.Outbound {
	t.Helper()
	p := filepath.Join(t.TempDir(), "report.txt")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return core.Outbound{ID: 21, Conv: core.ConvKey{Interface: "slack", Chat: chat, Thread: "990.000001"}, ReplyTo: "990.000001", SlackOwnerTag: true, File: &core.File{Path: p, Name: "report.txt"}}
}

func ownerMentionSlack(t *testing.T) *ownerEnv {
	t.Helper()
	f := newSlackFake(t)
	f.allowWorkUser = true
	e := &ownerEnv{f: f}
	botless := map[string]bool{"G9": true, "G8": true, "D7": true, "C08": true, "G7": true, "D6": true}
	c5Posts := 0
	f.setHook(func(w http.ResponseWriter, r *http.Request, args map[string]any) bool {
		userToken := r.Header.Get("Authorization") == "Bearer test-work-user"
		method := strings.TrimPrefix(r.URL.Path, "/")
		channel := str(args["channel"])
		if channel == "" {
			channel = str(args["channel_id"])
		}
		fail := func(code string) bool {
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": code})
			return true
		}
		if userToken {
			e.mu.Lock()
			e.calls = append(e.calls, method)
			if method == "chat.postMessage" {
				e.posts = append(e.posts, args)
			}
			if method == "files.completeUploadExternal" {
				e.completes = append(e.completes, args)
			}
			e.mu.Unlock()
			// A file ID belongs to the token that asked for it (the bot's is Fout).
			switch method {
			case "files.getUploadURLExternal":
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "upload_url": f.srv.URL + "/upload", "file_id": "Fowner"})
				return true
			case "files.completeUploadExternal":
				if files, _ := args["files"].([]any); len(files) != 1 || files[0].(map[string]any)["id"] != "Fowner" {
					return fail("file_not_found")
				}
			}
			return false
		}
		e.mu.Lock()
		usersFail := e.usersFail
		e.mu.Unlock()
		if method == "users.info" && usersFail != "" {
			return fail(usersFail)
		}
		if botless[channel] {
			switch method {
			case "conversations.history", "conversations.replies", "conversations.info", "chat.postMessage", "reactions.add", "files.completeUploadExternal":
				switch channel {
				case "C08":
					return fail("not_in_channel")
				case "G7", "D6":
					return fail("no_permission")
				}
				return fail("channel_not_found")
			}
		}
		if channel == "C5" {
			switch method {
			case "chat.postMessage":
				if c5Posts++; c5Posts > 1 {
					return fail("not_in_channel")
				}
			case "conversations.history", "conversations.replies":
				if c5Posts > 0 {
					return fail("not_in_channel")
				}
			}
		}
		if method == "conversations.info" && channel == "Dbot" {
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "channel": map[string]any{"id": "Dbot", "is_im": true, "user": "Uowner"}})
			return true
		}
		return false
	})
	s, st := testSlack(t, f)
	s.botID = "Ubot"
	s.opt.WorkOwnerID = "Uowner"
	s.opt.Access = &core.Access{Owners: map[string]bool{"slack:uowner@example.test": true}}
	s.workUser = newAPI(f.srv.URL, "test-work-user", nil)
	s.workUser.pause = s.bot.pause
	s.ownerBotDM = "Dbot"
	s.readyOnce.Do(func() { close(s.ready) })
	if err := st.SetSlackWatch("C08", core.SlackWatch{Mode: core.SlackWatchAnswer}); err != nil {
		t.Fatal(err)
	}
	e.s = s
	return e
}

// demote leaves Uowner configured as the work owner without the owner role.
func (e *ownerEnv) demote() {
	e.s.opt.Access = &core.Access{Owners: map[string]bool{"slack:someone@example.test": true}}
}

func authorizedPayload(m eventMessage, auth string) []byte {
	payload := map[string]any{"type": "event_callback", "event_id": "E" + m.TS, "event": m}
	if auth != "" {
		payload["authorizations"] = []map[string]any{{"team_id": "Ttest", "user_id": auth, "is_bot": auth == "Ubot"}}
	}
	raw, _ := json.Marshal(payload)
	return raw
}

func stageAuthorized(t *testing.T, s *Slack, m eventMessage, auth string) {
	t.Helper()
	if err := s.opt.Store.StageEvent("slack", "E"+m.TS, authorizedPayload(m, auth)); err != nil {
		t.Fatal(err)
	}
}

// processStaged runs the stored event as the ingress loop does; accept may
// fail to leave the event pending for a replay.
func processStaged(t *testing.T, s *Slack, ts string, fail error) (core.Inbound, bool) {
	t.Helper()
	e, ok, err := s.opt.Store.Event("slack", "E"+ts)
	if err != nil || !ok {
		t.Fatalf("event not staged: %v", err)
	}
	var got core.Inbound
	seen := false
	err = s.process(context.Background(), e, func(_ context.Context, in core.Inbound) error { got, seen = in, true; return fail })
	if !errors.Is(err, fail) {
		t.Fatal(err)
	}
	return got, seen
}

// authorizedEvent stages and processes one event as Slack delivers it to the
// work-user installation, so admission sees the authorizations list.
func authorizedEvent(t *testing.T, s *Slack, m eventMessage, auth string) (core.Inbound, bool) {
	t.Helper()
	stageAuthorized(t, s, m, auth)
	return processStaged(t, s, m.TS, nil)
}

func TestOwnerMentionAnywhereAdmission(t *testing.T) {
	for _, tc := range []struct {
		name, chat, surface, user, text string
		admitted, private, tag          bool
	}{
		{name: "unwatched mpim", chat: "G9", surface: "mpim", user: "Uowner", text: "<@Ubot> summarize this", admitted: true, tag: true},
		{name: "unwatched private channel", chat: "G8", surface: "group", user: "Uowner", text: "what do you think <@Ubot>?", admitted: true, tag: true},
		{name: "colleague 1:1 DM", chat: "D7", surface: "im", user: "Uowner", text: "<@Ubot> draft a reply", admitted: true, tag: true},
		{name: "answer-watched channel", chat: "C08", surface: "channel", user: "Uowner", text: "<@Ubot> answer Margarita", admitted: true, tag: true},
		{name: "bot-member channel, user-only authorization", chat: "C1", surface: "channel", user: "Uowner", text: "<@Ubot> hello", admitted: true, tag: true},
		{name: "owner bot DM stays private", chat: "Dbot", surface: "im", user: "Uowner", text: "hello", admitted: true, private: true},
		{name: "owner bot DM tag stays private", chat: "Dbot", surface: "im", user: "Uowner", text: "<@Ubot> hello", admitted: true, private: true},
		{name: "non-owner mention", chat: "G9", surface: "mpim", user: "Uemployee", text: "<@Ubot> summarize this"},
		{name: "unmentioned command", chat: "G9", surface: "mpim", user: "Uowner", text: "!status"},
		{name: "unmentioned owner text", chat: "G8", surface: "group", user: "Uowner", text: "lunch?"},
		{name: "connector post as owner", chat: "G9", surface: "mpim", user: "Uowner", text: "<@Ubot> look *Sent using* <@UCLAUDE>"},
		{name: "own fallback reply", chat: "G9", surface: "mpim", user: "Uowner", text: "AI assistant covering for <@Uowner>.\n\nSee <@Ubot>"},
		{name: "own away reply", chat: "G9", surface: "mpim", user: "Uowner", text: workAttribution("Uowner") + "\n\nSee <@Ubot>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := ownerMentionSlack(t)
			got, seen := authorizedEvent(t, e.s, e.f.event(tc.chat, tc.surface, tc.user, tc.text, ""), "Uowner")
			if seen != tc.admitted {
				t.Fatalf("admitted %t, want %t: %+v", seen, tc.admitted, got)
			}
			if !seen {
				if calls := e.userCalls(); len(calls) != 0 {
					t.Fatalf("refused event used the owner token: %v", calls)
				}
				return
			}
			if got.Ambient || got.ConversationWork != nil || got.Private != tc.private || got.SlackOwnerTag != tc.tag || got.From.SlackUserID != "Uowner" {
				t.Fatalf("not a normal owner turn: %+v", got)
			}
		})
	}
	t.Run("failed bot DM lookup keeps colleague DM tag public", func(t *testing.T) {
		e := ownerMentionSlack(t)
		e.s.ownerBotDM = ""
		got, seen := authorizedEvent(t, e.s, e.f.event("D7", "im", "Uowner", "<@Ubot> hi", ""), "Uowner")
		if !seen || got.Private || !got.SlackOwnerTag || !strings.Contains(got.Context, "1:1 DM with another person") {
			t.Fatalf("colleague DM tag lost or private: %+v", got)
		}
	})
	t.Run("failed bot DM lookup keeps bot DM tag private", func(t *testing.T) {
		e := ownerMentionSlack(t)
		e.s.ownerBotDM = ""
		got, seen := authorizedEvent(t, e.s, e.f.event("Dbot", "im", "Uowner", "<@Ubot> hi", ""), "Uowner")
		if !seen || !got.Private || got.SlackOwnerTag {
			t.Fatalf("bot DM tag lost privacy: %+v", got)
		}
		if calls := e.userCalls(); len(calls) != 0 {
			t.Fatalf("bot DM used the owner token: %v", calls)
		}
	})
	t.Run("demoted work owner never uses the owner token", func(t *testing.T) {
		e := ownerMentionSlack(t)
		e.demote()
		e.f.messages = append(e.f.messages, map[string]any{"channel": "G9", "ts": "999.000001", "user": "Umargarita", "text": "secret"})
		if got, seen := authorizedEvent(t, e.s, e.f.event("G9", "mpim", "Uowner", "<@Ubot> summarize", ""), "Uowner"); seen {
			t.Fatalf("demoted owner tag admitted: %+v", got)
		}
		if calls := e.userCalls(); len(calls) != 0 {
			t.Fatalf("demoted owner used the owner token: %v", calls)
		}
	})
	t.Run("control retry in colleague DM stays public", func(t *testing.T) {
		e := ownerMentionSlack(t)
		m := e.f.event("D7", "im", "Uowner", "<@Ubot> stop", "")
		stageAuthorized(t, e.s, m, "Uowner")
		retry := errors.New("downstream not ready")
		first, seen := processStaged(t, e.s, m.TS, retry)
		if !seen || first.Private || !first.SlackOwnerTag {
			t.Fatalf("control tag: %+v", first)
		}
		replay, seen := processStaged(t, e.s, m.TS, nil)
		if !seen || replay.Private || !replay.SlackOwnerTag {
			t.Fatalf("control replay changed admission: %+v", replay)
		}
	})
	t.Run("employee bot DM stays private", func(t *testing.T) {
		e := ownerMentionSlack(t)
		got, seen := authorizedEvent(t, e.s, e.f.event("Demployee", "im", "Uemployee", "hello", ""), "Ubot")
		if !seen || !got.Private || got.SlackOwnerTag {
			t.Fatalf("employee DM with the bot lost privacy: %+v", got)
		}
		if calls := e.userCalls(); len(calls) != 0 {
			t.Fatalf("employee turn used the owner token: %v", calls)
		}
	})
	t.Run("employee mention in a bot channel never uses the owner token", func(t *testing.T) {
		e := ownerMentionSlack(t)
		got, seen := authorizedEvent(t, e.s, e.f.event("C1", "channel", "Uemployee", "<@Ubot> hi", ""), "Ubot")
		if !seen || got.SlackOwnerTag {
			t.Fatalf("employee mention: %+v", got)
		}
		if calls := e.userCalls(); len(calls) != 0 {
			t.Fatalf("employee turn used the owner token: %v", calls)
		}
	})
	t.Run("context from bot-less history", func(t *testing.T) {
		e := ownerMentionSlack(t)
		e.f.messages = append(e.f.messages, map[string]any{"channel": "G9", "ts": "999.000001", "user": "Umargarita", "text": "Which supplier ships Q1?"})
		got, seen := authorizedEvent(t, e.s, e.f.event("G9", "mpim", "Uowner", "<@Ubot> answer her", ""), "Uowner")
		if !seen || !strings.Contains(got.Context, "Which supplier ships Q1?") || strings.Contains(got.Context, "live history fetch failed") {
			t.Fatalf("context missing prior channel message: %+v", got)
		}
	})
	t.Run("context from bot-less thread", func(t *testing.T) {
		e := ownerMentionSlack(t)
		e.f.messages = append(e.f.messages,
			map[string]any{"channel": "G9", "ts": "999.000001", "user": "Umargarita", "text": "Thread root"},
			map[string]any{"channel": "G9", "thread_ts": "999.000001", "ts": "999.000002", "user": "Umargarita", "text": "Which carrier for Q2?"})
		got, seen := authorizedEvent(t, e.s, e.f.event("G9", "mpim", "Uowner", "<@Ubot> answer her", "999.000001"), "Uowner")
		if !seen || !strings.Contains(got.Context, "Which carrier for Q2?") || strings.Contains(got.Context, "live history fetch failed") {
			t.Fatalf("context missing prior thread message: %+v", got)
		}
	})
}

func TestOwnerMentionReplyFallback(t *testing.T) {
	const prefix = "AI assistant covering for <@Uowner>.\n\n"
	seed := func(f *slackFake, m map[string]any) {
		f.mu.Lock()
		f.messages = append(f.messages, m)
		f.mu.Unlock()
	}
	for _, chat := range []string{"G9", "G8", "D7", "C08"} {
		t.Run("top-level "+chat, func(t *testing.T) {
			e := ownerMentionSlack(t)
			seed(e.f, map[string]any{"channel": chat, "ts": "990.000001", "user": "Uowner", "text": "<@Ubot> summarize"})
			out := core.Outbound{Conv: core.ConvKey{Interface: "slack", Chat: chat, Thread: "990.000001"}, ReplyTo: "990.000001", SlackOwnerTag: true, Text: "Summary."}
			if err := e.s.Send(context.Background(), out); err != nil {
				t.Fatal(err)
			}
			posts := e.userPosts()
			if len(posts) != 1 || str(posts[0]["text"]) != prefix+"Summary." || posts[0]["thread_ts"] != "990.000001" || posts[0]["channel"] != chat {
				t.Fatalf("wrong fallback delivery: %v", posts)
			}
			if calls := e.userCalls(); len(calls) != 1 {
				t.Fatalf("owner token did more than post: %v", calls)
			}
		})
	}
	t.Run("thread reply and multipart", func(t *testing.T) {
		e := ownerMentionSlack(t)
		seed(e.f, map[string]any{"channel": "G9", "ts": "990.000001", "user": "Uemployee", "text": "root"})
		seed(e.f, map[string]any{"channel": "G9", "thread_ts": "990.000001", "ts": "990.000002", "user": "Uowner", "text": "<@Ubot> details"})
		long := strings.Repeat("word <@Ubot> ", 700)
		out := core.Outbound{ID: 7, Conv: core.ConvKey{Interface: "slack", Chat: "G9", Thread: "990.000001"}, ReplyTo: "990.000002", SlackOwnerTag: true, Text: long}
		if err := e.s.Send(context.Background(), out); err != nil {
			t.Fatal(err)
		}
		posts := e.userPosts()
		if len(posts) < 2 {
			t.Fatalf("expected multipart fallback, got %d posts", len(posts))
		}
		for _, p := range posts {
			if !strings.HasPrefix(str(p["text"]), prefix) || len([]rune(str(p["text"]))) > 4000 {
				t.Fatalf("part without attribution or oversize: %q", str(p["text"]))
			}
		}
		// The owner-token output reads back as the owner's: never a new tag,
		// never his own reply that would stop answer coverage.
		e.f.mu.Lock()
		var authored []map[string]any
		for _, m := range e.f.messages {
			if m["user"] == "Uowner" && m["bot_id"] == "" {
				authored = append(authored, m)
			}
		}
		e.f.mu.Unlock()
		if len(authored) != len(posts) {
			t.Fatalf("owner-token posts not recorded as the owner's: %d of %d", len(authored), len(posts))
		}
		for _, m := range authored {
			ev := eventMessage{Type: "message", Channel: "G9", ChannelType: "mpim", User: "Uowner", Text: str(m["text"]), ThreadTS: "990.000001", TS: str(m["ts"])}
			if ok, _, _, err := e.s.admission(authorizedPayload(ev, "Uowner")); ok || err != nil {
				t.Fatalf("own fallback part re-admitted: %v %q", err, ev.Text)
			}
		}
		if err := e.s.CheckSlackOwnerReply(context.Background(), out.Conv, "990.000002", "user"); err != nil {
			t.Fatalf("fallback parts counted as the owner's reply: %v", err)
		}
		// A router retry reconciles through the work user and sends nothing twice.
		out.Attempt = 1
		if err := e.s.Send(context.Background(), out); err != nil {
			t.Fatal(err)
		}
		if again := e.userPosts(); len(again) != len(posts) {
			t.Fatalf("retry duplicated parts: %d then %d", len(posts), len(again))
		}
	})
	t.Run("bot removed after part one", func(t *testing.T) {
		e := ownerMentionSlack(t)
		seed(e.f, map[string]any{"channel": "C5", "ts": "990.000001", "user": "Uowner", "text": "<@Ubot> details"})
		out := core.Outbound{ID: 8, Conv: core.ConvKey{Interface: "slack", Chat: "C5", Thread: "990.000001"}, ReplyTo: "990.000001", SlackOwnerTag: true, Text: strings.Repeat("word ", 1500)}
		if err := e.s.Send(context.Background(), out); err != nil {
			t.Fatal(err)
		}
		delivered := func() map[string]int {
			ids := map[string]int{}
			e.f.mu.Lock()
			defer e.f.mu.Unlock()
			for _, m := range e.f.messages {
				meta, _ := m["metadata"].(map[string]any)
				payload, _ := meta["event_payload"].(map[string]any)
				if id := str(payload["delivery_id"]); id != "" {
					ids[id]++
				}
			}
			return ids
		}
		ids := delivered()
		if ids["8#1"] != 1 || ids["8#2"] != 1 || len(ids) < 2 {
			t.Fatalf("parts not delivered once each: %v", ids)
		}
		for id, n := range ids {
			if n != 1 {
				t.Fatalf("part %s delivered %d times", id, n)
			}
		}
		for _, p := range e.userPosts() {
			meta, _ := p["metadata"].(map[string]any)
			if payload, _ := meta["event_payload"].(map[string]any); payload["delivery_id"] == "8#1" {
				t.Fatal("owner token reposted the bot's part one")
			}
		}
		// A retry reconciles the mixed bot and owner parts; nothing reposts.
		out.Attempt = 1
		before := len(e.userPosts())
		if err := e.s.Send(context.Background(), out); err != nil {
			t.Fatal(err)
		}
		if after := delivered(); len(e.userPosts()) != before || len(after) != len(ids) {
			t.Fatalf("retry reposted: %v", after)
		}
	})
	for _, tc := range []struct {
		name    string
		tag     bool
		demoted bool
	}{
		{name: "untagged reply"},
		{name: "demoted owner at delivery", tag: true, demoted: true},
	} {
		t.Run("refused "+tc.name, func(t *testing.T) {
			e := ownerMentionSlack(t)
			seed(e.f, map[string]any{"channel": "G9", "ts": "990.000001", "user": "Uowner", "text": "<@Ubot> summarize"})
			if tc.demoted {
				e.demote()
			}
			out := core.Outbound{ID: 9, Conv: core.ConvKey{Interface: "slack", Chat: "G9", Thread: "990.000001"}, ReplyTo: "990.000001", SlackOwnerTag: tc.tag, Text: "Reply."}
			for _, attempt := range []int{0, 1} {
				out.Attempt = attempt
				var ae *apiError
				if err := e.s.Send(context.Background(), out); !errors.As(err, &ae) || ae.Code != "channel_not_found" {
					t.Fatalf("want bot channel error, got %v", err)
				}
			}
			if calls := e.userCalls(); len(calls) != 0 {
				t.Fatalf("used the owner token: %v", calls)
			}
		})
	}
	t.Run("bot-member channel uses the bot", func(t *testing.T) {
		e := ownerMentionSlack(t)
		seed(e.f, map[string]any{"channel": "C1", "ts": "990.000001", "user": "Uowner", "text": "<@Ubot> hi"})
		out := core.Outbound{Conv: core.ConvKey{Interface: "slack", Chat: "C1", Thread: "990.000001"}, ReplyTo: "990.000001", SlackOwnerTag: true, Text: "Hi."}
		if err := e.s.Send(context.Background(), out); err != nil {
			t.Fatal(err)
		}
		if len(e.userCalls()) != 0 || !e.f.hasText("Hi.") || e.f.hasText("covering for") {
			t.Fatal("bot-member reply fell back to the owner token")
		}
	})
	t.Run("reaction-only reply degrades to text", func(t *testing.T) {
		e := ownerMentionSlack(t)
		seed(e.f, map[string]any{"channel": "G9", "ts": "990.000001", "user": "Uowner", "text": "<@Ubot> thanks"})
		out := core.Outbound{Conv: core.ConvKey{Interface: "slack", Chat: "G9", Thread: "990.000001"}, ReplyTo: "990.000001", SlackOwnerTag: true,
			Reactions: []core.Reaction{{MsgID: "990.000001", Emoji: "thumbsup"}}}
		if err := e.s.Send(context.Background(), out); err != nil {
			t.Fatal(err)
		}
		posts := e.userPosts()
		if len(posts) != 1 || str(posts[0]["text"]) != prefix+":thumbsup:" {
			t.Fatalf("wrong reaction fallback: %v", posts)
		}
	})
	t.Run("untagged reaction-only failure keeps the warning", func(t *testing.T) {
		e := ownerMentionSlack(t)
		conv := core.ConvKey{Interface: "slack", Chat: "G9", Thread: "990.000001"}
		if err := e.s.opt.Store.SaveProgress(store.Progress{Turn: 11, Conv: conv, TS: "990.000005", Phase: "done"}); err != nil {
			t.Fatal(err)
		}
		out := core.Outbound{TurnID: 11, Conv: conv, ReplyTo: "990.000001", Reactions: []core.Reaction{{MsgID: "990.000001", Emoji: "thumbsup"}}}
		_ = e.s.Send(context.Background(), out) // the warning may land in the status message
		if !e.f.hasText("Could not confirm Slack reaction delivery.") || e.f.hasText(":thumbsup:") {
			t.Fatal("reaction failure warning replaced")
		}
		status := false
		for _, c := range e.f.all("chat.update") {
			status = status || strings.Contains(str(c.Body["text"]), "could not complete this request. Could not confirm Slack reaction delivery.")
		}
		if !status {
			t.Fatal("delivery failure status not set")
		}
		if calls := e.userCalls(); len(calls) != 0 {
			t.Fatalf("used the owner token: %v", calls)
		}
	})
}

func TestOwnerReplyCheckIgnoresMentionAttribution(t *testing.T) {
	f := newSlackFake(t)
	s, _ := testSlack(t, f)
	s.opt.WorkOwnerID = "UOWNER"
	f.messages = []map[string]any{
		{"channel": "C1", "thread_ts": "980.000001", "ts": "980.000002", "user": "UOWNER", "text": "AI assistant covering for <@UOWNER>.\n\nDone."},
		{"channel": "C1", "thread_ts": "980.000001", "ts": "980.000003", "user": "UOWNER", "text": workAttribution("UOWNER")},
	}
	route := core.ConvKey{Interface: "slack", Chat: "C1", Thread: "980.000001"}
	if err := s.CheckSlackOwnerReply(context.Background(), route, "980.000001", "bot"); err != nil {
		t.Fatalf("AI attribution counted as owner reply: %v", err)
	}
}

// Slack's no_permission is bot absence too: the tag keeps its owner-token
// context, colleague-DM handling and reply fallback.
func TestOwnerMentionNoPermission(t *testing.T) {
	t.Run("context and admission", func(t *testing.T) {
		e := ownerMentionSlack(t)
		e.f.messages = append(e.f.messages, map[string]any{"channel": "G7", "ts": "999.000001", "user": "Umargarita", "text": "Which supplier ships Q1?"})
		got, seen := authorizedEvent(t, e.s, e.f.event("G7", "group", "Uowner", "<@Ubot> answer her", ""), "Uowner")
		if !seen || !got.SlackOwnerTag || !strings.Contains(got.Context, "Which supplier ships Q1?") || strings.Contains(got.Context, "live history fetch failed") {
			t.Fatalf("no_permission context not read with the owner token: %+v", got)
		}
	})
	t.Run("bot DM lookup", func(t *testing.T) {
		e := ownerMentionSlack(t)
		e.s.ownerBotDM = ""
		got, seen := authorizedEvent(t, e.s, e.f.event("D6", "im", "Uowner", "<@Ubot> draft a reply", ""), "Uowner")
		if !seen || got.Private || !got.SlackOwnerTag || !strings.Contains(got.Context, "1:1 DM with another person") {
			t.Fatalf("no_permission DM not treated as a colleague DM: %+v", got)
		}
	})
	t.Run("reply fallback", func(t *testing.T) {
		e := ownerMentionSlack(t)
		out := core.Outbound{Conv: core.ConvKey{Interface: "slack", Chat: "G7", Thread: "990.000001"}, ReplyTo: "990.000001", SlackOwnerTag: true, Text: "Summary."}
		if err := e.s.Send(context.Background(), out); err != nil {
			t.Fatal(err)
		}
		if posts := e.userPosts(); len(posts) != 1 || str(posts[0]["text"]) != "AI assistant covering for <@Uowner>.\n\nSummary." {
			t.Fatalf("wrong no_permission fallback: %v", posts)
		}
	})
}

// A verification that may succeed later is no denial: the tagged event stays
// pending and the reply stays retryable, then each goes through once.
func TestOwnerMentionTransientVerification(t *testing.T) {
	unreadable := func(t *testing.T, e *ownerEnv) func() {
		restore := e.s.opt.Access
		e.s.opt.Access = &core.Access{Dir: t.TempDir()} // no access files: ErrAccessUnavailable
		return func() { e.s.opt.Access = restore }
	}
	t.Run("ingress waits for access files", func(t *testing.T) {
		e := ownerMentionSlack(t)
		m := e.f.event("G9", "mpim", "Uowner", "<@Ubot> summarize", "")
		stageAuthorized(t, e.s, m, "Uowner")
		restore := unreadable(t, e)
		if got, seen := processStaged(t, e.s, m.TS, core.ErrAccessUnavailable); seen {
			t.Fatalf("admitted while access unreadable: %+v", got)
		}
		if calls := e.userCalls(); len(calls) != 0 {
			t.Fatalf("used the owner token while access unreadable: %v", calls)
		}
		restore()
		got, seen := processStaged(t, e.s, m.TS, nil)
		if !seen || !got.SlackOwnerTag {
			t.Fatalf("event not kept pending for replay: %+v", got)
		}
	})
	cases := []struct {
		name    string
		breakIt func(*testing.T, *ownerEnv) func()
	}{
		{"access files unreadable", unreadable},
		{"owner lookup unavailable", func(t *testing.T, e *ownerEnv) func() {
			e.mu.Lock()
			e.usersFail = "service_unavailable"
			e.mu.Unlock()
			return func() { e.mu.Lock(); e.usersFail = ""; e.mu.Unlock() }
		}},
	}
	for _, tc := range cases {
		t.Run("reply retries: "+tc.name, func(t *testing.T) {
			e := ownerMentionSlack(t)
			out := core.Outbound{ID: 12, Conv: core.ConvKey{Interface: "slack", Chat: "G9", Thread: "990.000001"}, ReplyTo: "990.000001", SlackOwnerTag: true, Text: "Summary."}
			restore := tc.breakIt(t, e)
			err := e.s.Send(context.Background(), out)
			var ae *apiError
			if err == nil || errors.As(err, new(router.PermanentError)) || (errors.As(err, &ae) && ae.Code == "channel_not_found") {
				t.Fatalf("want a retryable error, got %v", err)
			}
			if calls := e.userCalls(); len(calls) != 0 {
				t.Fatalf("used the owner token before verification: %v", calls)
			}
			restore()
			out.Attempt = 1
			if err := e.s.Send(context.Background(), out); err != nil {
				t.Fatal(err)
			}
			if posts := e.userPosts(); len(posts) != 1 || str(posts[0]["text"]) != "AI assistant covering for <@Uowner>.\n\nSummary." {
				t.Fatalf("retry did not deliver once: %v", posts)
			}
		})
	}
	for _, tc := range cases {
		t.Run("upload retries: "+tc.name, func(t *testing.T) {
			e := ownerMentionSlack(t)
			out := ownerFile(t, "G9", "hello")
			restore := tc.breakIt(t, e)
			err := e.s.Send(context.Background(), out)
			var ae *apiError
			if err == nil || errors.As(err, new(router.PermanentError)) || (errors.As(err, &ae) && ae.Code == "channel_not_found") {
				t.Fatalf("want a retryable error, got %v", err)
			}
			if calls := e.userCalls(); len(calls) != 0 {
				t.Fatalf("used the owner token before verification: %v", calls)
			}
			if e.f.hasText("File upload") {
				t.Fatal("held-back upload reported as failed")
			}
			restore()
			out.Attempt = 1
			if err := e.s.Send(context.Background(), out); err != nil {
				t.Fatal(err)
			}
			if got := e.userCompletes(); len(got) != 1 || e.f.hasText("File upload") {
				t.Fatalf("retry did not deliver the file once: %v", got)
			}
		})
	}
}

// An upload that stops before its completion call for a passing reason posted
// nothing: no warning, the file stays, and the retry delivers it once.
func TestOwnerMentionUploadTransientFailure(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail func(http.ResponseWriter, *http.Request) bool
	}{
		{"upload URL", func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path != "/files.getUploadURLExternal" || r.Header.Get("Authorization") != "Bearer test-work-user" {
				return false
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		}},
		{"bot upload URL", func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path != "/files.getUploadURLExternal" {
				return false
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		}},
		{"transfer rejected", func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path != "/upload" {
				return false
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			return true
		}},
		{"transfer dropped", func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path != "/upload" {
				return false
			}
			panic(http.ErrAbortHandler)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := ownerMentionSlack(t)
			var down atomic.Bool
			down.Store(true)
			serve := e.f.srv.Config.Handler
			e.f.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !down.Load() || !tc.fail(w, r) {
					serve.ServeHTTP(w, r)
				}
			})
			out := ownerFile(t, "G9", "hello")
			if err := e.s.Send(context.Background(), out); err == nil || errors.As(err, new(router.PermanentError)) {
				t.Fatalf("want a retryable error, got %v", err)
			}
			if len(e.f.all("chat.postMessage")) != 0 || len(e.userCompletes()) != 0 {
				t.Fatal("transient upload failure reported or completed")
			}
			if body, err := os.ReadFile(out.File.Path); err != nil || string(body) != "hello" {
				t.Fatalf("queued file not intact: %q %v", body, err)
			}
			down.Store(false)
			out.Attempt = 1
			if err := e.s.Send(context.Background(), out); err != nil {
				t.Fatal(err)
			}
			if got := e.userCompletes(); len(got) != 1 || len(e.f.all("chat.postMessage")) != 0 {
				t.Fatalf("retry did not deliver the file once: %v", got)
			}
		})
	}
}

// A caption that fits its file only without the owner's attribution follows
// the file in full, attributed, instead of overflowing the initial comment.
func TestOwnerMentionCaptionBoundary(t *testing.T) {
	const prefix = "AI assistant covering for <@Uowner>.\n\n"
	limit := slackReplyPartRunes - len(prefix)
	for _, tc := range []struct {
		name string
		size int
		fits bool
	}{{"at the limit", limit, true}, {"over the limit", limit + 1, false}, {"fits only bare", slackReplyPartRunes, false}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("MEMENTO_PROCESSING", "1")
			e := ownerMentionSlack(t)
			caption := strings.Repeat("word ", tc.size/5+1)[:tc.size-1] + "z"
			if got := e.s.CaptionFits(caption); got != tc.fits {
				t.Fatalf("CaptionFits = %v", got)
			}
			bin, _ := fakeharness.Install(t, "claude")
			u, err := user.Current()
			if err != nil {
				t.Fatal(err)
			}
			r := router.New(router.Options{Access: *e.s.opt.Access, Order: []string{"claude"}, MaxParallel: 2, Accounts: sameUser{harness.Accounts{RunAs: map[core.Role]core.RunAs{core.RoleOwner: {User: u.Username, Path: bin}}}}, Log: log.New(io.Discard, "", 0), OutboxDir: e.s.opt.DataDir + "/outbox"}, e.s.opt.Store, e.s)
			cancel, done := startRouter(t, r)
			defer func() {
				cancel()
				if err := <-done; err != nil {
					t.Error(err)
				}
			}()
			select {
			case <-e.f.connected:
			case <-time.After(3 * time.Second):
				t.Fatal("socket did not start")
			}
			e.f.pushAuthorized(e.f.event("D7", "im", "Uowner", "<@Ubot> make WRITE=report.txt:hello WRITE64=report.txt.caption:"+base64.StdEncoding.EncodeToString([]byte(caption)), ""), "Uowner")
			posted := func() (n int) {
				for _, p := range e.userPosts() {
					if str(p["text"]) == prefix+caption {
						n++
					}
				}
				return n
			}
			waitFor(t, "file and caption delivered", func() bool { return len(e.userCompletes()) == 1 && (tc.fits || posted() == 1) })
			waitFor(t, "router idle", r.Idle)
			comment, texts := strings.TrimSpace(prefix), 1
			if tc.fits {
				comment, texts = prefix+caption, 0
			}
			if c := e.userCompletes()[0]; c["initial_comment"] != comment || posted() != texts {
				t.Fatalf("caption not delivered once in full: %d texts, comment of %d", posted(), len(str(c["initial_comment"])))
			}
		})
	}
	t.Run("no work owner", func(t *testing.T) {
		s, _ := testSlack(t, newSlackFake(t))
		if !s.CaptionFits(strings.Repeat("word ", slackReplyPartRunes/5)) {
			t.Fatal("reserved room for an attribution that cannot apply")
		}
	})
}

// Where the bot is absent, a file answering the owner's tag goes out through
// his token, attributed; every other upload stays with the bot.
func TestOwnerMentionUpload(t *testing.T) {
	const prefix = "AI assistant covering for <@Uowner>."
	body := strings.Repeat("full body ", 5000)
	for _, tc := range []struct{ name, chat, caption, comment string }{
		{"mpim", "G9", "", prefix},
		{"colleague DM", "D7", "", prefix},
		{"not_in_channel", "C08", "", prefix},
		{"no_permission", "G7", "", prefix},
		{"caption", "D7", "**Draft** for <@U1>", prefix + "\n\n*Draft* for &lt;@U1&gt;"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := ownerMentionSlack(t)
			out := ownerFile(t, tc.chat, body)
			out.File.Caption = tc.caption
			if err := e.s.Send(context.Background(), out); err != nil {
				t.Fatal(err)
			}
			if calls := strings.Join(e.userCalls(), " "); calls != "files.getUploadURLExternal files.completeUploadExternal" {
				t.Fatalf("owner token calls: %s", calls)
			}
			c := e.userCompletes()[0]
			if c["channel_id"] != tc.chat || c["thread_ts"] != "990.000001" || c["initial_comment"] != tc.comment {
				t.Fatalf("complete: %v", c)
			}
			if got := e.uploaded(); len(got) != 2 || got[0] != body || got[1] != body {
				t.Fatalf("want the whole file sent per token, got %d uploads", len(got))
			}
			if len(e.f.all("users.info")) != 1 {
				t.Fatal("owner not verified live once")
			}
			if e.f.hasText("File upload") {
				t.Fatal("delivered file reported as failed")
			}
			// Slack echoes it as the owner's file message: never a new tag.
			ev := eventMessage{Type: "message", Subtype: "file_share", Channel: tc.chat, ChannelType: "im", User: "Uowner", Text: str(c["initial_comment"]) + " <@Ubot>", TS: "1000.000001"}
			if ok, _, _, err := e.s.admission(authorizedPayload(ev, "Uowner")); ok || err != nil {
				t.Fatalf("own upload re-admitted: %v", err)
			}
		})
	}
	t.Run("bot joined", func(t *testing.T) {
		e := ownerMentionSlack(t)
		out := ownerFile(t, "C1", body)
		out.File.Caption = "Report"
		if err := e.s.Send(context.Background(), out); err != nil {
			t.Fatal(err)
		}
		done := e.f.all("files.completeUploadExternal")
		if len(e.userCalls()) != 0 || len(e.uploaded()) != 1 || len(done) != 1 || done[0].Body["initial_comment"] != "Report" {
			t.Fatalf("bot upload changed: %v %v", e.userCalls(), done)
		}
	})
	for _, tc := range []struct {
		name string
		edit func(*ownerEnv, *core.Outbound)
	}{
		{"untagged", func(_ *ownerEnv, o *core.Outbound) { o.SlackOwnerTag = false }},
		{"watch reply", func(_ *ownerEnv, o *core.Outbound) { o.SlackOwnerMention = "Uowner" }},
		{"demoted owner", func(e *ownerEnv, _ *core.Outbound) { e.demote() }},
		{"deleted owner", func(e *ownerEnv, _ *core.Outbound) {
			u := e.f.users["Uowner"]
			u.Deleted = true
			e.f.users["Uowner"] = u
		}},
		{"unknown owner", func(e *ownerEnv, _ *core.Outbound) { delete(e.f.users, "Uowner") }},
		{"no owner token", func(e *ownerEnv, _ *core.Outbound) { e.s.workUser = nil }},
	} {
		t.Run("refused "+tc.name, func(t *testing.T) {
			e := ownerMentionSlack(t)
			out := ownerFile(t, "G9", body)
			tc.edit(e, &out)
			var ae *apiError
			if err := e.s.Send(context.Background(), out); !errors.As(err, &ae) || ae.Code != "channel_not_found" {
				t.Fatalf("want bot channel error, got %v", err)
			}
			if calls := e.userCalls(); len(calls) != 0 {
				t.Fatalf("used the owner token: %v", calls)
			}
			// The warning is still tried; a watch reply's is fenced first.
			if out.SlackOwnerMention == "" && !e.f.hasText("File upload failed: report.txt:") {
				t.Fatal("no upload warning")
			}
		})
	}
	for _, failover := range []string{"", "slack:uowner@example.test"} {
		t.Run(map[bool]string{true: "owner upload failure warns", false: "owner upload failure fails over"}[failover == ""], func(t *testing.T) {
			e := ownerMentionSlack(t)
			hook := e.f.hook
			e.f.setHook(func(w http.ResponseWriter, r *http.Request, args map[string]any) bool {
				if r.URL.Path == "/files.getUploadURLExternal" && r.Header.Get("Authorization") == "Bearer test-work-user" {
					_, _ = w.Write([]byte(`{"ok":false,"error":"missing_scope"}`))
					return true
				}
				return hook(w, r, args)
			})
			out := ownerFile(t, "G9", body)
			out.Failover = failover
			err := e.s.Send(context.Background(), out)
			if failover != "" {
				// The router copies the file to the owner's private chat instead.
				if !errors.As(err, new(router.PermanentError)) || len(e.f.all("chat.postMessage")) != 0 || len(e.userPosts()) != 0 {
					t.Fatalf("want a permanent failure and no warning, got %v", err)
				}
				if _, err := os.Stat(out.File.Path); err != nil {
					t.Fatal(err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			posts := e.userPosts()
			if len(posts) != 1 || !strings.Contains(str(posts[0]["text"]), "File upload failed: report.txt: slack API: missing_scope") {
				t.Fatalf("no warning through the owner token: %v", posts)
			}
		})
	}
}
