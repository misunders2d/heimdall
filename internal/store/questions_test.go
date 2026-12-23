package store

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/misunders2d/heimdall/internal/core"
)

// A question's messages are known by the platform's IDs, in the private
// chat of the identity it was sent to, also after its text was pruned;
// nothing is kept for other rows.
func TestQuestionAt(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "h.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	dm := core.ConvKey{Interface: "telegram", Chat: "42"}
	add := func(out core.Outbound, ids ...string) int64 {
		t.Helper()
		out.Conv = dm
		id, err := s.Enqueue(out)
		if err != nil {
			t.Fatal(err)
		}
		for _, msg := range ids {
			if err := s.SentAs(id, msg); err != nil {
				t.Fatal(err)
			}
		}
		return id
	}
	one := add(core.Outbound{Text: "first", PrivateTo: "telegram:42", Question: "MEL-1/ask/1/1"}, "10", "11")
	add(core.Outbound{Text: "second", PrivateTo: "telegram:42", Question: "MEL-1/ask/1/2"}, "12")
	add(core.Outbound{Text: "a notice", PrivateTo: "telegram:42"}, "13")
	add(core.Outbound{Text: "an answer", Formatted: true}, "14")
	add(core.Outbound{Text: "plain"}, "15")
	if err := s.Sent(one); err != nil {
		t.Fatal(err)
	}
	if _, err := s.PruneText(context.Background(), time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	topic, group := dm, dm
	topic.Thread, group.Chat = "7", "-1"
	for _, tc := range []struct {
		chat           core.ConvKey
		msg, who, want string
	}{
		{dm, "10", "telegram:42", "MEL-1/ask/1/1"},
		{topic, "11", "telegram:42", "MEL-1/ask/1/1"},
		{dm, "12", "telegram:42", "MEL-1/ask/1/2"},
		{dm, "1", "telegram:42", ""},
		{dm, "13", "telegram:42", ""},
		{dm, "14", "telegram:42", ""},
		{dm, "15", "telegram:42", ""},
		{dm, "10", "telegram:43", ""},
		{group, "10", "telegram:42", ""},
		{core.ConvKey{Interface: "slack", Chat: "42"}, "10", "telegram:42", ""},
	} {
		if got, err := s.QuestionAt(tc.chat, tc.msg, tc.who); err != nil || got != tc.want {
			t.Errorf("%+v %s %s: %q %v, want %q", tc.chat, tc.msg, tc.who, got, err, tc.want)
		}
	}
}
