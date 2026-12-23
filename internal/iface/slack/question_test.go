package slack

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/misunders2d/heimdall/internal/core"
)

// Plain words in a thread of the private chat name the thread's root; a
// top-level message, a file, a shared message or a channel names nothing.
func TestThreadReplyNamesItsRoot(t *testing.T) {
	f := newSlackFake(t)
	s, _ := readySlack(t, f)
	for name, tc := range map[string]struct {
		chat, surface, text, thread string
		change                      func(*eventMessage)
		want                        string
	}{
		"thread reply": {"D1", "im", "Blue", "999.000001", nil, "999.000001"},
		"formatted, with a URL": {"D1", "im", "*Blue* &amp; like <https://example.com/blue>", "999.000001", func(m *eventMessage) {
			m.Blocks = []any{map[string]any{"type": "rich_text", "elements": []any{map[string]any{"type": "rich_text_section", "elements": []any{
				map[string]any{"type": "text", "text": "Blue", "style": map[string]any{"bold": true}},
				map[string]any{"type": "text", "text": " & like "},
				map[string]any{"type": "link", "url": "https://example.com/blue"},
			}}}}}
		}, "999.000001"},
		"top level":   {"D1", "im", "Blue", "", nil, ""},
		"thread root": {"D1", "im", "Blue", "", func(m *eventMessage) { m.ThreadTS = m.TS }, ""},
		"channel":     {"C1", "channel", "<@Ubot> Blue", "999.000001", nil, ""},
		"a file":      {"D1", "im", "Blue", "999.000001", func(m *eventMessage) { m.Subtype, m.Files = "file_share", []slackFile{{ID: "F1", Name: "a.txt"}} }, ""},
		"a shared message": {"D1", "im", "Blue", "999.000001", func(m *eventMessage) {
			m.Attachments = []any{map[string]any{"is_msg_unfurl": true, "is_share": true, "text": "someone else's words", "author_name": "S"}}
		}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			m := f.event(tc.chat, tc.surface, "Uowner", tc.text, tc.thread)
			if tc.change != nil {
				tc.change(&m)
			}
			var got *core.Inbound
			directEvent(t, s, m, func(_ context.Context, in core.Inbound) error { got = &in; return nil })
			if got == nil || got.ReplyToBot != tc.want {
				t.Fatalf("got %+v, want reply to %q", got, tc.want)
			}
		})
	}
}

// Send tells the timestamp of every message it posted: at once, found again
// after an unclear answer, and found again on a later attempt.
func TestSendNamesItsMessages(t *testing.T) {
	f := newSlackFake(t)
	s, _ := readySlack(t, f)
	send := func(id int64, attempt int, text string) (ids []string) {
		t.Helper()
		if err := s.Send(context.Background(), core.Outbound{ID: id, Attempt: attempt, Conv: core.ConvKey{Interface: "slack", Chat: "D1"}, Text: text, Sent: func(ts string) { ids = append(ids, ts) }}); err != nil {
			t.Fatal(err)
		}
		return ids
	}
	posted := func(from int) (ids []string) {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, m := range f.messages[from:] {
			ids = append(ids, str(m["ts"]))
		}
		return ids
	}
	one := send(1, 0, "one")
	if len(one) != 1 || !slices.Equal(one, posted(0)) {
		t.Fatalf("one message: told %v, posted %v", one, posted(0))
	}
	if again := send(1, 1, "one"); !slices.Equal(again, one) || len(posted(0)) != 1 {
		t.Fatalf("a later attempt: told %v, posted %v", again, posted(0))
	}
	if parts := send(2, 0, strings.Repeat("a long line of text\n", 500)); len(parts) < 2 || !slices.Equal(parts, posted(1)) {
		t.Fatalf("parts: told %v, posted %v", parts, posted(1))
	}
	// The post arrived, its answer did not.
	n := len(posted(0))
	f.setHook(func(w http.ResponseWriter, r *http.Request, args map[string]any) bool {
		if r.URL.Path != "/chat.postMessage" {
			return false
		}
		f.mu.Lock()
		f.messages = append(f.messages, map[string]any{"channel": args["channel"], "ts": "1000.900000", "user": "Ubot", "bot_id": "Bbot", "text": args["text"], "metadata": args["metadata"]})
		f.mu.Unlock()
		w.WriteHeader(http.StatusServiceUnavailable)
		return true
	})
	if got := send(3, 0, "three"); !slices.Equal(got, []string{"1000.900000"}) || len(posted(n)) != 1 {
		t.Fatalf("unclear answer: told %v, posted %v", got, posted(n))
	}
}
