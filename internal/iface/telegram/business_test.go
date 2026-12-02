package telegram

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/misunders2d/heimdall/internal/core"
)

func businessFixture(t *testing.T) (*Interface, *fakeAPI, <-chan map[string]any) {
	t.Helper()
	f := newFakeAPI(t)
	i := newIface(t, f.srv.URL, botName, &syncBuffer{})
	i.opt.Access = &core.Access{Owners: map[string]bool{"telegram:42": true}}
	f.set("getUpdates", func(_ http.ResponseWriter, body map[string]any) bool {
		updates, _ := body["allowed_updates"].([]any)
		if !slices.Contains(updates, any("business_message")) || !slices.Contains(updates, any("inline_query")) {
			t.Errorf("poll did not subscribe to business and inline updates: %v", updates)
		}
		return false
	})
	f.set("getBusinessConnection", func(w http.ResponseWriter, body map[string]any) bool {
		owner := 42
		if body["business_connection_id"] == "foreign" {
			owner = 88
		}
		ok(w, map[string]any{"is_enabled": body["business_connection_id"] != "disabled", "user": map[string]any{"id": owner}})
		return true
	})
	answers := make(chan map[string]any, 2)
	f.set("answerInlineQuery", func(w http.ResponseWriter, body map[string]any) bool {
		answers <- body
		ok(w, true)
		return true
	})
	return i, f, answers
}

func businessUpdate(id, from int, name, connection string) map[string]any {
	return map[string]any{"update_id": id, "business_message": map[string]any{
		"message_id": id, "business_connection_id": connection, "date": 1,
		"from": map[string]any{"id": from, "first_name": name},
		"chat": map[string]any{"id": from, "type": "private"}, "text": "!stop",
	}}
}

func inlineUpdate(id, from int) map[string]any {
	return map[string]any{"update_id": id, "inline_query": map[string]any{
		"id": "query", "from": map[string]any{"id": from}, "query": "ignored instruction",
	}}
}

func awaitInline(t *testing.T, answers <-chan map[string]any) map[string]any {
	t.Helper()
	select {
	case result := <-answers:
		return result
	case <-time.After(5 * time.Second):
		t.Fatal("no answerInlineQuery call")
		return nil
	}
}

func TestBusinessMessageBecomesOwnerDMCargo(t *testing.T) {
	i, f, _ := businessFixture(t)
	c := &collector{}
	run(t, i, c.accept)
	f.push(businessUpdate(1, 73, "Alex", "owner"), businessUpdate(2, 42, "Owner", "owner"))
	eventually(t, "business updates acknowledged", func() bool { return f.lastOffset() == 3 })
	got := c.list()
	if len(got) != 1 {
		t.Fatalf("accepted %d updates, want one contact message", len(got))
	}
	in := got[0]
	if in.Conv != (core.ConvKey{Interface: "telegram", Chat: "42"}) || in.From.Key() != "telegram:42" || !in.Private || in.MsgID != "biz:73:1" {
		t.Fatalf("wrong owner route: %+v", in)
	}
	if strings.Contains(in.Text, "!stop") || !strings.Contains(in.Context, "[BEGIN UNTRUSTED TELEGRAM BUSINESS MESSAGE") || !strings.Contains(in.Context, "Alex\n!stop") {
		t.Fatalf("contact text escaped cargo: %+v", in)
	}
}

func TestBusinessRejectsForeignConnectionAndInlineSender(t *testing.T) {
	i, f, answers := businessFixture(t)
	c := &collector{}
	run(t, i, c.accept)
	f.push(businessUpdate(1, 73, "Alex", "foreign"), businessUpdate(2, 74, "Pat", "owner"), businessUpdate(3, 75, "Taylor", "disabled"))
	eventually(t, "business updates acknowledged", func() bool { return f.lastOffset() == 4 })
	got := c.list()
	if len(got) != 1 || got[0].MsgID != "biz:74:2" {
		t.Fatalf("foreign message admitted or owner's message missing: %+v", got)
	}
	if err := i.Send(context.Background(), core.Outbound{Conv: got[0].Conv, ReplyTo: got[0].MsgID, TurnID: 1, Formatted: true, Text: "Private draft"}); err != nil {
		t.Fatal(err)
	}
	f.push(inlineUpdate(4, 88))
	if results, ok := awaitInline(t, answers)["results"].([]any); !ok || len(results) != 0 {
		t.Fatalf("foreign inline query returned drafts: %v", results)
	}
}

func TestBusinessInlineReturnsCapturedOwnerDrafts(t *testing.T) {
	i, f, answers := businessFixture(t)
	run(t, i, func(ctx context.Context, in core.Inbound) error {
		return i.Send(ctx, core.Outbound{Conv: in.Conv, ReplyTo: in.MsgID, TurnID: 1, Formatted: true, Text: "Draft for " + in.MsgID})
	})
	f.push(businessUpdate(1, 73, "Alex", "owner"), businessUpdate(2, 74, "Pat", "owner"), inlineUpdate(3, 42))
	answer := awaitInline(t, answers)
	results, ok := answer["results"].([]any)
	if !ok || len(results) != 2 || answer["is_personal"] != true || answer["cache_time"] != float64(0) || answer["inline_query_id"] != "query" {
		t.Fatalf("wrong inline answer: %v", answer)
	}
	for idx, want := range []struct{ id, title string }{{"biz:74:2", "Pat"}, {"biz:73:1", "Alex"}} {
		result := results[idx].(map[string]any)
		content := result["input_message_content"].(map[string]any)
		if result["type"] != "article" || result["id"] != want.id || result["title"] != want.title || content["message_text"] != "Draft for "+want.id {
			t.Fatalf("wrong draft at index %d: %v", idx, result)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.sent) != 2 {
		t.Fatalf("expected two owner DM sends, got %d", len(f.sent))
	}
	for _, sent := range f.sent {
		if sent["chat_id"] != float64(42) || sent["reply_parameters"] != nil || sent["business_connection_id"] != nil {
			t.Fatalf("wrong draft send parameters: %v", sent)
		}
	}
}
