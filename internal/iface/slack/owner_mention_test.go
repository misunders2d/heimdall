package slack

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/misunders2d/heimdall/internal/core"
)

// ownerMentionSlack has a verified work-user token. G9 (mpim), G8 (private
// channel), D7 (owner's 1:1 DM with a colleague) and C08 (answer-watched
// channel) do not include the bot; C1 does.
func ownerMentionSlack(t *testing.T) (*Slack, *slackFake, func() []map[string]any) {
	t.Helper()
	f := newSlackFake(t)
	f.allowWorkUser = true
	var mu sync.Mutex
	var userPosts []map[string]any
	botless := map[string]bool{"G9": true, "G8": true, "D7": true, "C08": true}
	f.setHook(func(w http.ResponseWriter, r *http.Request, args map[string]any) bool {
		userToken := r.Header.Get("Authorization") == "Bearer test-work-user"
		method := strings.TrimPrefix(r.URL.Path, "/")
		if !userToken && botless[str(args["channel"])] {
			switch method {
			case "conversations.history", "conversations.replies", "conversations.info", "chat.postMessage", "reactions.add":
				code := "channel_not_found"
				if str(args["channel"]) == "C08" {
					code = "not_in_channel"
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": code})
				return true
			}
		}
		if userToken && method == "chat.postMessage" {
			mu.Lock()
			userPosts = append(userPosts, args)
			mu.Unlock()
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
	return s, f, func() []map[string]any {
		mu.Lock()
		defer mu.Unlock()
		return append([]map[string]any(nil), userPosts...)
	}
}

// authorizedEvent stages and processes one event as Slack delivers it to the
// work-user installation, so admission sees the authorizations list.
func authorizedEvent(t *testing.T, s *Slack, m eventMessage, auth string) (core.Inbound, bool) {
	t.Helper()
	payload := map[string]any{"type": "event_callback", "event_id": "E" + m.TS, "event": m}
	if auth != "" {
		payload["authorizations"] = []map[string]any{{"team_id": "Ttest", "user_id": auth, "is_bot": auth == "Ubot"}}
	}
	raw, _ := json.Marshal(payload)
	if err := s.opt.Store.StageEvent("slack", "E"+m.TS, raw); err != nil {
		t.Fatal(err)
	}
	e, ok, err := s.opt.Store.Event("slack", "E"+m.TS)
	if err != nil || !ok {
		t.Fatalf("event not staged: %v", err)
	}
	var got core.Inbound
	seen := false
	if err := s.process(context.Background(), e, func(_ context.Context, in core.Inbound) error { got, seen = in, true; return nil }); err != nil {
		t.Fatal(err)
	}
	return got, seen
}

func TestOwnerMentionAnywhereAdmission(t *testing.T) {
	for _, tc := range []struct {
		name, chat, surface, user, text string
		admitted, private               bool
	}{
		{name: "unwatched mpim", chat: "G9", surface: "mpim", user: "Uowner", text: "<@Ubot> summarize this", admitted: true},
		{name: "unwatched private channel", chat: "G8", surface: "group", user: "Uowner", text: "what do you think <@Ubot>?", admitted: true},
		{name: "colleague 1:1 DM", chat: "D7", surface: "im", user: "Uowner", text: "<@Ubot> draft a reply", admitted: true},
		{name: "answer-watched channel", chat: "C08", surface: "channel", user: "Uowner", text: "<@Ubot> answer Margarita", admitted: true},
		{name: "bot-member channel, user-only authorization", chat: "C1", surface: "channel", user: "Uowner", text: "<@Ubot> hello", admitted: true},
		{name: "owner bot DM stays private", chat: "Dbot", surface: "im", user: "Uowner", text: "hello", admitted: true, private: true},
		{name: "non-owner mention", chat: "G9", surface: "mpim", user: "Uemployee", text: "<@Ubot> summarize this"},
		{name: "unmentioned command", chat: "G9", surface: "mpim", user: "Uowner", text: "!status"},
		{name: "unmentioned owner text", chat: "G8", surface: "group", user: "Uowner", text: "lunch?"},
		{name: "connector post as owner", chat: "G9", surface: "mpim", user: "Uowner", text: "<@Ubot> look *Sent using* <@UCLAUDE>"},
		{name: "own fallback reply", chat: "G9", surface: "mpim", user: "Uowner", text: "AI assistant covering for <@Uowner>.\n\nSee <@Ubot>"},
		{name: "own away reply", chat: "G9", surface: "mpim", user: "Uowner", text: workAttribution("Uowner") + "\n\nSee <@Ubot>"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, f, _ := ownerMentionSlack(t)
			got, seen := authorizedEvent(t, s, f.event(tc.chat, tc.surface, tc.user, tc.text, ""), "Uowner")
			if seen != tc.admitted {
				t.Fatalf("admitted %t, want %t: %+v", seen, tc.admitted, got)
			}
			if !seen {
				return
			}
			if got.Ambient || got.ConversationWork != nil || got.Private != tc.private || got.From.SlackUserID != "Uowner" {
				t.Fatalf("not a normal owner turn: %+v", got)
			}
		})
	}
	t.Run("third-party DM refused without a verified bot DM", func(t *testing.T) {
		s, f, _ := ownerMentionSlack(t)
		s.ownerBotDM = ""
		if got, seen := authorizedEvent(t, s, f.event("D7", "im", "Uowner", "<@Ubot> hi", ""), "Uowner"); seen {
			t.Fatalf("admitted: %+v", got)
		}
	})
	t.Run("employee bot DM stays private", func(t *testing.T) {
		s, f, _ := ownerMentionSlack(t)
		got, seen := authorizedEvent(t, s, f.event("Demployee", "im", "Uemployee", "hello", ""), "Ubot")
		if !seen || !got.Private {
			t.Fatalf("employee DM with the bot lost privacy: %+v", got)
		}
	})
	t.Run("context from bot-less history", func(t *testing.T) {
		s, f, _ := ownerMentionSlack(t)
		f.messages = append(f.messages, map[string]any{"channel": "G9", "ts": "999.000001", "user": "Umargarita", "text": "Which supplier ships Q1?"})
		got, seen := authorizedEvent(t, s, f.event("G9", "mpim", "Uowner", "<@Ubot> answer her", ""), "Uowner")
		if !seen || !strings.Contains(got.Context, "Which supplier ships Q1?") || strings.Contains(got.Context, "live history fetch failed") {
			t.Fatalf("context missing prior channel message: %+v", got)
		}
	})
	t.Run("context from bot-less thread", func(t *testing.T) {
		s, f, _ := ownerMentionSlack(t)
		f.messages = append(f.messages,
			map[string]any{"channel": "G9", "ts": "999.000001", "user": "Umargarita", "text": "Thread root"},
			map[string]any{"channel": "G9", "thread_ts": "999.000001", "ts": "999.000002", "user": "Umargarita", "text": "Which carrier for Q2?"})
		got, seen := authorizedEvent(t, s, f.event("G9", "mpim", "Uowner", "<@Ubot> answer her", "999.000001"), "Uowner")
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
			s, f, userPosts := ownerMentionSlack(t)
			seed(f, map[string]any{"channel": chat, "ts": "990.000001", "user": "Uowner", "text": "<@Ubot> summarize"})
			out := core.Outbound{Conv: core.ConvKey{Interface: "slack", Chat: chat, Thread: "990.000001"}, ReplyTo: "990.000001", Text: "Summary."}
			if err := s.Send(context.Background(), out); err != nil {
				t.Fatal(err)
			}
			posts := userPosts()
			if len(posts) != 1 || str(posts[0]["text"]) != prefix+"Summary." || posts[0]["thread_ts"] != "990.000001" || posts[0]["channel"] != chat {
				t.Fatalf("wrong fallback delivery: %v", posts)
			}
		})
	}
	t.Run("thread reply and multipart", func(t *testing.T) {
		s, f, userPosts := ownerMentionSlack(t)
		seed(f, map[string]any{"channel": "G9", "ts": "990.000001", "user": "Uemployee", "text": "root"})
		seed(f, map[string]any{"channel": "G9", "thread_ts": "990.000001", "ts": "990.000002", "user": "Uowner", "text": "<@Ubot> details"})
		long := strings.Repeat("word ", 1500)
		out := core.Outbound{ID: 7, Conv: core.ConvKey{Interface: "slack", Chat: "G9", Thread: "990.000001"}, ReplyTo: "990.000002", Text: long}
		if err := s.Send(context.Background(), out); err != nil {
			t.Fatal(err)
		}
		posts := userPosts()
		if len(posts) < 2 {
			t.Fatalf("expected multipart fallback, got %d posts", len(posts))
		}
		for _, p := range posts {
			if !strings.HasPrefix(str(p["text"]), prefix) {
				t.Fatalf("part without attribution: %q", str(p["text"]))
			}
		}
		// A router retry reconciles through the work user and sends nothing twice.
		out.Attempt = 1
		if err := s.Send(context.Background(), out); err != nil {
			t.Fatal(err)
		}
		if again := userPosts(); len(again) != len(posts) {
			t.Fatalf("retry duplicated parts: %d then %d", len(posts), len(again))
		}
	})
	for _, tc := range []struct {
		name string
		msg  map[string]any
	}{
		{"employee mention", map[string]any{"user": "Uemployee", "text": "<@Ubot> summarize"}},
		{"owner without mention", map[string]any{"user": "Uowner", "text": "summarize"}},
		{"connector post", map[string]any{"user": "Uowner", "text": "<@Ubot> hi *Sent using* <@UCLAUDE>"}},
		{"own attributed reply", map[string]any{"user": "Uowner", "text": "AI assistant covering for <@Uowner>.\n\n<@Ubot>"}},
		{"bot message", map[string]any{"user": "Uowner", "bot_id": "B1", "text": "<@Ubot> hi"}},
		{"missing message", nil},
	} {
		t.Run("refused "+tc.name, func(t *testing.T) {
			s, f, userPosts := ownerMentionSlack(t)
			if tc.msg != nil {
				tc.msg["channel"], tc.msg["ts"] = "G9", "990.000001"
				seed(f, tc.msg)
			}
			out := core.Outbound{Conv: core.ConvKey{Interface: "slack", Chat: "G9", Thread: "990.000001"}, ReplyTo: "990.000001", Text: "Reply."}
			var ae *apiError
			if err := s.Send(context.Background(), out); !errors.As(err, &ae) || ae.Code != "channel_not_found" {
				t.Fatalf("want bot channel error, got %v", err)
			}
			if posts := userPosts(); len(posts) != 0 {
				t.Fatalf("posted as owner: %v", posts)
			}
		})
	}
	t.Run("bot-member channel uses the bot", func(t *testing.T) {
		s, f, userPosts := ownerMentionSlack(t)
		seed(f, map[string]any{"channel": "C1", "ts": "990.000001", "user": "Uowner", "text": "<@Ubot> hi"})
		out := core.Outbound{Conv: core.ConvKey{Interface: "slack", Chat: "C1", Thread: "990.000001"}, ReplyTo: "990.000001", Text: "Hi."}
		if err := s.Send(context.Background(), out); err != nil {
			t.Fatal(err)
		}
		if len(userPosts()) != 0 || !f.hasText("Hi.") || f.hasText("covering for") {
			t.Fatal("bot-member reply fell back to the owner token")
		}
	})
	t.Run("reaction-only reply degrades to text", func(t *testing.T) {
		s, f, userPosts := ownerMentionSlack(t)
		seed(f, map[string]any{"channel": "G9", "ts": "990.000001", "user": "Uowner", "text": "<@Ubot> thanks"})
		out := core.Outbound{Conv: core.ConvKey{Interface: "slack", Chat: "G9", Thread: "990.000001"}, ReplyTo: "990.000001",
			Reactions: []core.Reaction{{MsgID: "990.000001", Emoji: "thumbsup"}}}
		if err := s.Send(context.Background(), out); err != nil {
			t.Fatal(err)
		}
		posts := userPosts()
		if len(posts) != 1 || str(posts[0]["text"]) != prefix+":thumbsup:" {
			t.Fatalf("wrong reaction fallback: %v", posts)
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
