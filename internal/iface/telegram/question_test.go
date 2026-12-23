package telegram

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/misunders2d/heimdall/internal/core"
)

// Only the person's own plain words, sent privately as a reply to one of
// the bot's messages, name the message they reply to.
func TestReplyToBotNamed(t *testing.T) {
	reply := func(id int, chat int64, kind string, to int64, change func(m map[string]any)) map[string]any {
		m := msg(id, chat, kind, 42, "Blue")
		if to != 0 {
			m["reply_to_message"] = msg(500, chat, kind, to, "Blue or red?")
		}
		if change != nil {
			change(m)
		}
		return m
	}
	api := newFakeAPI(t)
	api.files["p.jpg"] = []byte("\xff\xd8\xff")
	photo := []any{map[string]any{"file_id": "id:p.jpg", "file_unique_id": "P", "width": 1, "height": 1}}
	cases := []struct {
		name string
		m    map[string]any
		want string
	}{
		{"reply to the bot", reply(1, 42, "private", botID, nil), "500"},
		{"in a private topic", reply(2, 42, "private", botID, func(m map[string]any) { m["is_topic_message"], m["message_thread_id"] = true, 9 }), "500"},
		{"no reply", reply(3, 42, "private", 0, nil), ""},
		{"reply to a person", reply(4, 42, "private", 42, nil), ""},
		{"group", reply(5, -100, "supergroup", botID, nil), ""},
		{"forward", reply(6, 42, "private", botID, func(m map[string]any) {
			m["forward_origin"] = map[string]any{"type": "user", "date": 1700000000, "sender_user": map[string]any{"id": 9, "first_name": "S"}}
		}), ""},
		{"with a picture", reply(7, 42, "private", botID, func(m map[string]any) { delete(m, "text"); m["caption"], m["photo"] = "Blue", photo }), ""},
		{"with a URL", reply(8, 42, "private", botID, func(m map[string]any) {
			m["text"], m["entities"] = "Like https://example.com/blue", []any{map[string]any{"type": "url", "offset": 5, "length": 24}}
			m["link_preview_options"] = map[string]any{"url": "https://example.com/blue"}
		}), "500"},
		{"with a hidden link", reply(9, 42, "private", botID, func(m map[string]any) {
			m["entities"] = []any{map[string]any{"type": "text_link", "offset": 0, "length": 4, "url": "https://example.com/blue"}}
		}), ""},
	}
	var logs syncBuffer
	i := newIface(t, api.srv.URL, botName, &logs)
	i.opt.UploadDir = t.TempDir()
	c := &collector{}
	for n, tc := range cases {
		api.push(upd(n+1, tc.m))
	}
	stop := run(t, i, c.accept)
	eventually(t, "accepted", func() bool { return len(c.list()) == len(cases) })
	stop()
	for n, in := range c.list() {
		if in.ReplyToBot != cases[n].want {
			t.Errorf("%s: %q, want %q", cases[n].name, in.ReplyToBot, cases[n].want)
		}
	}
}

// Send tells the ID of every message it posted, also when a formatted one
// went out plain; an answer without an ID is still a delivered message.
func TestSendNamesItsMessages(t *testing.T) {
	api := newFakeAPI(t)
	var logs syncBuffer
	i := newIface(t, api.srv.URL, botName, &logs)
	next, result := 100, any(nil)
	api.set("sendMessage", func(w http.ResponseWriter, body map[string]any) bool {
		if body["parse_mode"] != nil {
			fail(w, http.StatusBadRequest, "Bad Request: can't parse entities", 0)
			return true
		}
		next++
		if result != nil {
			ok(w, result)
		} else {
			ok(w, map[string]any{"message_id": next, "chat": map[string]any{"id": 42, "type": "private"}, "date": 1})
		}
		return true
	})
	send := func(text string, formatted bool) (ids []string) {
		t.Helper()
		if err := i.Send(context.Background(), core.Outbound{ID: 1, Conv: core.ConvKey{Interface: "telegram", Chat: "42"}, Text: text, Formatted: formatted, Sent: func(id string) { ids = append(ids, id) }}); err != nil {
			t.Fatal(err)
		}
		return ids
	}
	if got := send("one", false); !slices.Equal(got, []string{"101"}) {
		t.Fatalf("plain %v", got)
	}
	if got := send(strings.Repeat("long line\n", 700), false); !slices.Equal(got, []string{"102", "103"}) {
		t.Fatalf("chunks %v", got)
	}
	if got := send("*bad", true); !slices.Equal(got, []string{"104"}) {
		t.Fatalf("plain retry %v", got)
	}
	result = true
	if got := send("no id", false); got != nil {
		t.Fatalf("no id %v", got)
	}
}
