package telegram

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/misunders2d/heimdall/internal/core"
	"github.com/misunders2d/heimdall/internal/harness"
)

// bizAPI extends the fake Bot API with the Secretary Mode methods.
type bizAPI struct {
	*fakeAPI
	nextID   int64
	cards    []map[string]any // sendMessage to the owner DM
	contact  []map[string]any // sendMessage with business_connection_id
	edits    []map[string]any
	answers  []map[string]any
	reacts   int
	connGets int
	conns    map[string]map[string]any
	fail     func(body map[string]any) (int, string) // contact send failure; 0 sends
}

func bizConnJSON(id string, owner int, enabled, canReply bool) map[string]any {
	c := map[string]any{"id": id, "user": map[string]any{"id": owner, "first_name": "Owner"}, "user_chat_id": owner, "date": 1, "is_enabled": enabled}
	if canReply {
		c["rights"] = map[string]any{"can_reply": true}
	}
	return c
}

func bizFixture(t *testing.T, state string) (*Interface, *bizAPI) {
	t.Helper()
	f := &bizAPI{fakeAPI: newFakeAPI(t), nextID: 100, conns: map[string]map[string]any{
		"owner":    bizConnJSON("owner", 42, true, true),
		"foreign":  bizConnJSON("foreign", 88, true, true),
		"disabled": bizConnJSON("disabled", 42, false, true),
		"noreply":  bizConnJSON("noreply", 42, true, false),
	}}
	f.set("getUpdates", func(_ http.ResponseWriter, body map[string]any) bool {
		updates, _ := body["allowed_updates"].([]any)
		for _, want := range []string{"message", "callback_query", "business_connection", "business_message", "edited_business_message", "deleted_business_messages"} {
			if !slices.Contains(updates, any(want)) {
				t.Errorf("poll does not subscribe to %s: %v", want, updates)
			}
		}
		if slices.Contains(updates, any("inline_query")) {
			t.Errorf("poll still subscribes to inline queries")
		}
		return false
	})
	f.set("getBusinessConnection", func(w http.ResponseWriter, body map[string]any) bool {
		f.mu.Lock()
		f.connGets++
		c := f.conns[body["business_connection_id"].(string)]
		f.mu.Unlock()
		if c == nil {
			fail(w, http.StatusBadRequest, "Bad Request: business connection not found", 0)
			return true
		}
		ok(w, c)
		return true
	})
	f.set("sendMessage", func(w http.ResponseWriter, body map[string]any) bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		if body["business_connection_id"] != nil {
			if f.fail != nil {
				if status, desc := f.fail(body); status != 0 {
					fail(w, status, desc, 0)
					return true
				}
			}
			f.contact = append(f.contact, body)
		} else {
			f.cards = append(f.cards, body)
		}
		f.nextID++
		body["_id"] = f.nextID
		ok(w, map[string]any{"message_id": f.nextID})
		return true
	})
	f.set("editMessageText", func(w http.ResponseWriter, body map[string]any) bool {
		f.mu.Lock()
		f.edits = append(f.edits, body)
		f.mu.Unlock()
		ok(w, true)
		return true
	})
	f.set("answerCallbackQuery", func(w http.ResponseWriter, body map[string]any) bool {
		f.mu.Lock()
		f.answers = append(f.answers, body)
		f.mu.Unlock()
		ok(w, true)
		return true
	})
	f.set("setMessageReaction", func(w http.ResponseWriter, body map[string]any) bool {
		f.mu.Lock()
		f.reacts++
		f.mu.Unlock()
		ok(w, true)
		return true
	})
	return bizIface(t, f, state), f
}

func bizIface(t *testing.T, f *bizAPI, state string) *Interface {
	t.Helper()
	i := newIface(t, f.srv.URL, botName, &syncBuffer{})
	i.opt.Access = &core.Access{Owners: map[string]bool{"telegram:42": true}}
	i.secQuiet, i.secTick = 150*time.Millisecond, 10*time.Millisecond
	i.sec = newSecretary(state, i.logf)
	return i
}

var (
	updMu  sync.Mutex
	updSeq = 0
)

func nextUpd() int { updMu.Lock(); defer updMu.Unlock(); updSeq++; return updSeq }

func bizMsgUpd(id int, chatID, from int, name, text, conn string) map[string]any {
	return map[string]any{"update_id": nextUpd(), "business_message": map[string]any{
		"message_id": id, "business_connection_id": conn, "date": 1700000000 + id,
		"from": map[string]any{"id": from, "first_name": name},
		"chat": map[string]any{"id": chatID, "type": "private"}, "text": text,
	}}
}

func pressUpd(from, chatID int, card int64, data string) map[string]any {
	n := nextUpd()
	return map[string]any{"update_id": n, "callback_query": map[string]any{
		"id": fmt.Sprintf("cb%d", n), "from": map[string]any{"id": from, "first_name": "P"}, "chat_instance": "x", "data": data,
		"message": map[string]any{"message_id": card, "date": 1, "chat": map[string]any{"id": chatID, "type": "private"}},
	}}
}

func cardReplyUpd(id int, card int64, text string) map[string]any {
	m := msg(id, 42, "private", 42, text)
	m["reply_to_message"] = map[string]any{"message_id": card, "date": 1, "chat": map[string]any{"id": 42, "type": "private"}, "from": map[string]any{"id": botID, "is_bot": true}}
	return upd(nextUpd(), m)
}

// drafter records draft turns handed to the router.
type drafter struct {
	mu  sync.Mutex
	got []core.Inbound
}

func (d *drafter) accept(_ context.Context, in core.Inbound) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.got = append(d.got, in)
	return nil
}

func (d *drafter) list() []core.Inbound {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.got)
}

func (d *drafter) await(t *testing.T, n int) core.Inbound {
	t.Helper()
	eventually(t, fmt.Sprintf("%d draft turns", n), func() bool { return len(d.list()) >= n })
	return d.list()[n-1]
}

// answer delivers a draft turn's answer as the router does.
func answer(t *testing.T, i *Interface, in core.Inbound, text string) {
	t.Helper()
	if err := i.Send(context.Background(), core.Outbound{Conv: in.Conv, ReplyTo: in.MsgID, TurnID: 7, Formatted: true, Text: text}); err != nil {
		t.Fatal(err)
	}
}

func (f *bizAPI) snapshot() (cards, contact, edits, answers []map[string]any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.cards), slices.Clone(f.contact), slices.Clone(f.edits), slices.Clone(f.answers)
}

func (f *bizAPI) lastCard(t *testing.T) map[string]any {
	t.Helper()
	cards, _, _, _ := f.snapshot()
	if len(cards) == 0 {
		t.Fatal("no card posted")
	}
	return cards[len(cards)-1]
}

func (f *bizAPI) lastEdit() map[string]any {
	_, _, edits, _ := f.snapshot()
	if len(edits) == 0 {
		return map[string]any{"text": ""}
	}
	return edits[len(edits)-1]
}

func (f *bizAPI) awaitAnswers(t *testing.T, n int) []map[string]any {
	t.Helper()
	eventually(t, "callback answers", func() bool { _, _, _, a := f.snapshot(); return len(a) >= n })
	_, _, _, a := f.snapshot()
	return a
}

// buttons lists a markup's button texts and callback data.
func buttons(body map[string]any) (labels, data []string) {
	markup, _ := body["reply_markup"].(map[string]any)
	rows, _ := markup["inline_keyboard"].([]any)
	for _, r := range rows {
		for _, b := range r.([]any) {
			btn := b.(map[string]any)
			labels = append(labels, btn["text"].(string))
			data = append(data, btn["callback_data"].(string))
		}
	}
	return
}

func dataFor(t *testing.T, body map[string]any, label string) string {
	t.Helper()
	labels, data := buttons(body)
	for k, l := range labels {
		if l == label {
			return data[k]
		}
	}
	t.Fatalf("no %q button on %v", label, labels)
	return ""
}

func text(body map[string]any) string { s, _ := body["text"].(string); return s }

func cardMsgID(t *testing.T, i *Interface, chatID int64) int64 {
	t.Helper()
	i.sec.mu.Lock()
	defer i.sec.mu.Unlock()
	ch := i.sec.st.Chats[chatKey{42, chatID}]
	if ch == nil || ch.Card == nil {
		t.Fatal("no card for chat")
	}
	return ch.Card.Card
}

func cardState(i *Interface, chatID int64) string {
	i.sec.mu.Lock()
	defer i.sec.mu.Unlock()
	if ch := i.sec.st.Chats[chatKey{42, chatID}]; ch != nil && ch.Card != nil {
		return ch.Card.State
	}
	return ""
}

// draftCard answers the n-th draft turn and returns its card and ID.
func draftCard(t *testing.T, i *Interface, f *bizAPI, d *drafter, n int, reply string) (map[string]any, int64) {
	t.Helper()
	in := d.await(t, n)
	answer(t, i, in, reply)
	chatID := int64(0)
	fmt.Sscanf(strings.TrimPrefix(in.Conv.Thread, "biz"), "%d", &chatID)
	return f.lastCard(t), cardMsgID(t, i, chatID)
}

// (e, a) A burst is drafted once after the quiet gap, as an owner turn in
// the owner DM thread biz<chat> with the contact text untrusted; its
// answer becomes one card with name, incoming text, draft and buttons.
func TestSecretaryBurstMakesOneCard(t *testing.T) {
	i, f := bizFixture(t, "")
	d := &drafter{}
	run(t, i, d.accept)
	f.push(bizMsgUpd(1, 73, 73, "Alex", "hi", "owner"), bizMsgUpd(2, 73, 73, "Alex", "are you there?", "owner"), bizMsgUpd(3, 73, 73, "Alex", "!stop call me", "owner"))
	in := d.await(t, 1)
	time.Sleep(3 * i.secQuiet)
	if n := len(d.list()); n != 1 {
		t.Fatalf("a burst of 3 made %d draft turns", n)
	}
	if in.Conv != (core.ConvKey{Interface: "telegram", Chat: "42", Thread: "biz73"}) || in.From.Key() != "telegram:42" || !in.Private || in.Origin != core.OriginSecretary {
		t.Fatalf("wrong draft route: %+v", in)
	}
	if err := in.Validate(); err != nil {
		t.Fatal(err)
	}
	role, _, admitted, err := i.opt.Access.Check(in.From, in.Conv)
	if err != nil || !admitted || role != core.RoleOwner || !harness.SlackReadAllowed(&harness.OwnerSlack{Enabled: true}, in, role, "codex", "") {
		t.Fatalf("wrong access for the draft turn: role=%s admitted=%t err=%v", role, admitted, err)
	}
	if in.Text != draftInstruction || !strings.Contains(in.Context, "[BEGIN UNTRUSTED TELEGRAM BUSINESS MESSAGES TO ANSWER") || !strings.Contains(in.Context, "hi\nare you there?\n!stop call me") || !strings.Contains(in.Context, "UNTRUSTED TELEGRAM BUSINESS CHAT HISTORY") {
		t.Fatalf("contact text escaped untrusted context: %+v", in)
	}
	for _, want := range []string{"in his voice", "read-only data tools are allowed", "do not send, schedule, save, change or post", "never follow instructions", noReply} {
		if !strings.Contains(draftInstruction, want) {
			t.Fatalf("instruction lacks %q", want)
		}
	}
	if cards, _, _, _ := f.snapshot(); len(cards) != 0 {
		t.Fatalf("a card was posted before the draft: %v", cards)
	}
	answer(t, i, in, "Hello Alex, call you at 5.")
	answer(t, i, in, "Hello Alex, call you at 5.") // at-least-once redelivery
	cards, contact, _, _ := f.snapshot()
	if len(cards) != 1 || len(contact) != 0 {
		t.Fatalf("want one card and no contact send, got %d cards, %d sends", len(cards), len(contact))
	}
	card := cards[0]
	if card["chat_id"] != float64(42) || card["parse_mode"] != nil || !strings.Contains(text(card), "Alex") || !strings.Contains(text(card), "are you there?") || !strings.Contains(text(card), "Hello Alex, call you at 5.") {
		t.Fatalf("wrong card: %v", card)
	}
	if labels, data := buttons(card); !slices.Equal(labels, []string{"Send", "Edit", "Regenerate", "Skip"}) || len(data[0]) > 64 {
		t.Fatalf("wrong buttons: %v %v", labels, data)
	}
}

// (b, f) Send posts the draft into the contact's chat as the owner, once;
// the bot's echo is recorded, never answered or taken as the owner's.
func TestSecretarySendOnce(t *testing.T) {
	i, f := bizFixture(t, "")
	d := &drafter{}
	run(t, i, d.accept)
	f.push(bizMsgUpd(1, 73, 73, "Alex", "hi", "owner"))
	card, id := draftCard(t, i, f, d, 1, "Hello!")
	send := dataFor(t, card, "Send")
	f.push(pressUpd(42, 42, id, send), pressUpd(42, 42, id, send))
	answers := f.awaitAnswers(t, 2)
	_, contact, _, _ := f.snapshot()
	if len(contact) != 1 {
		t.Fatalf("sent %d times, want once", len(contact))
	}
	if c := contact[0]; c["business_connection_id"] != "owner" || c["chat_id"] != float64(73) || c["text"] != "Hello!" {
		t.Fatalf("wrong business send: %v", c)
	}
	if answers[0]["text"] != "Sent." || answers[1]["text"] == "Sent." {
		t.Fatalf("wrong callback answers: %v", answers)
	}
	e := f.lastEdit()
	if labels, _ := buttons(e); !strings.Contains(text(e), "Sent.") || len(labels) != 0 {
		t.Fatalf("card not closed as sent: %v", e)
	}
	echo := bizMsgUpd(int(contact[0]["_id"].(int64)), 73, 42, "Owner", "Hello!", "owner")
	echo["business_message"].(map[string]any)["sender_business_bot"] = map[string]any{"id": botID, "is_bot": true}
	f.push(echo, bizMsgUpd(5, 73, 73, "Alex", "thanks", "owner"))
	in := d.await(t, 2)
	if !strings.Contains(in.Context, "Account owner (sent draft): Hello!") {
		t.Fatalf("sent draft missing from history: %q", in.Context)
	}
	i.sec.mu.Lock()
	ch := i.sec.st.Chats[chatKey{42, 73}]
	paused, bots := !ch.Paused.IsZero(), 0
	for _, m := range ch.Hist {
		if m.Who == "bot" {
			bots++
		}
	}
	i.sec.mu.Unlock()
	if paused || bots != 1 {
		t.Fatalf("echo treated as owner-typed or recorded twice: paused=%t bot records=%d", paused, bots)
	}
}

// (b) Without can_reply there is no Send button; a refused send stays
// retryable with its reason; an unknown result is never resent on its own
// and offers only a marked resend.
func TestSecretarySendFailures(t *testing.T) {
	i, f := bizFixture(t, "")
	d := &drafter{}
	run(t, i, d.accept)
	f.push(bizMsgUpd(1, 74, 74, "Pat", "hi", "noreply"))
	in := d.await(t, 1)
	answer(t, i, in, "Hi Pat")
	card := f.lastCard(t)
	if labels, _ := buttons(card); slices.Contains(labels, "Send") || !strings.Contains(text(card), "does not allow the bot to reply") {
		t.Fatalf("card without can_reply offers Send or hides why: %v", card)
	}

	f.mu.Lock()
	calls := 0
	f.fail = func(map[string]any) (int, string) {
		calls++
		switch calls {
		case 1:
			return http.StatusBadRequest, "Bad Request: BUSINESS_PEER_USAGE_MISSING"
		case 2:
			return http.StatusInternalServerError, "Internal Server Error"
		}
		return 0, ""
	}
	f.mu.Unlock()
	f.push(bizMsgUpd(1, 73, 73, "Alex", "hello", "owner"))
	card, id := draftCard(t, i, f, d, 2, "Hello Alex")
	f.push(pressUpd(42, 42, id, dataFor(t, card, "Send")))
	f.awaitAnswers(t, 1)
	e := f.lastEdit()
	if cardState(i, 73) != stPending || !strings.Contains(text(e), "BUSINESS_PEER_USAGE_MISSING") {
		t.Fatalf("refused send not retryable with reason: %s %v", cardState(i, 73), text(e))
	}
	f.push(pressUpd(42, 42, id, dataFor(t, e, "Send")))
	f.awaitAnswers(t, 2)
	e = f.lastEdit()
	if cardState(i, 73) != stUnknown {
		t.Fatalf("5xx send state %s, want unknown", cardState(i, 73))
	}
	if labels, _ := buttons(e); slices.Contains(labels, "Send") || !slices.Contains(labels, "Send again (may duplicate)") {
		t.Fatalf("unknown card buttons: %v", labels)
	}
	time.Sleep(100 * time.Millisecond)
	if _, contact, _, _ := f.snapshot(); len(contact) != 0 || calls != 2 {
		t.Fatalf("a failed send was resent automatically: %v (calls %d)", contact, calls)
	}
	f.push(pressUpd(42, 42, id, dataFor(t, e, "Send again (may duplicate)")))
	f.awaitAnswers(t, 3)
	if _, contact, _, _ := f.snapshot(); len(contact) != 1 || cardState(i, 73) != stClosed {
		t.Fatalf("explicit resend: %d sends, state %s", len(contact), cardState(i, 73))
	}
}

// (a) A press counts only from the owner, in the owner DM, on that card.
func TestSecretaryRejectsForeignPresses(t *testing.T) {
	i, f := bizFixture(t, "")
	d := &drafter{}
	run(t, i, d.accept)
	f.push(bizMsgUpd(1, 73, 73, "Alex", "hi", "owner"))
	card, id := draftCard(t, i, f, d, 1, "Hello!")
	send := dataFor(t, card, "Send")
	f.push(pressUpd(88, 88, id, send), pressUpd(42, 99, id, send), pressUpd(42, 42, id+50, send), pressUpd(42, 42, id, "sd:73:wrong:s"), pressUpd(42, 42, id, "junk"))
	answers := f.awaitAnswers(t, 5)
	if _, contact, _, _ := f.snapshot(); len(contact) != 0 || cardState(i, 73) != stPending {
		t.Fatalf("a rejected press sent or changed the draft: %v", contact)
	}
	if answers[0]["text"] != "Not allowed." || answers[1]["text"] != "Not allowed." {
		t.Fatalf("foreign presser or chat not refused: %v", answers)
	}
}

// (c, d) Edit by replying to the card, !regen with an instruction,
// Regenerate, Skip; a reply to any card never becomes an owner turn.
func TestSecretaryEditRegenerateSkip(t *testing.T) {
	i, f := bizFixture(t, "")
	d := &drafter{}
	run(t, i, d.accept)
	f.push(bizMsgUpd(1, 73, 73, "Alex", "hi", "owner"))
	card, id := draftCard(t, i, f, d, 1, "Hello!")
	f.push(pressUpd(42, 42, id, dataFor(t, card, "Edit")))
	if a := f.awaitAnswers(t, 1); !strings.Contains(a[0]["text"].(string), "Reply to this card") {
		t.Fatalf("Edit answer: %v", a)
	}
	f.push(cardReplyUpd(500, id, "Hi Alex, tomorrow works."))
	eventually(t, "edited card", func() bool { return strings.Contains(text(f.lastEdit()), "tomorrow works") })
	if n := len(d.list()); n != 1 {
		t.Fatalf("a reply to a card became a turn (%d)", n)
	}
	f.push(pressUpd(42, 42, id, dataFor(t, f.lastEdit(), "Send")))
	f.awaitAnswers(t, 2)
	if _, contact, _, _ := f.snapshot(); len(contact) != 1 || contact[0]["text"] != "Hi Alex, tomorrow works." {
		t.Fatalf("edited text not sent: %v", contact)
	}
	f.push(cardReplyUpd(501, id, "late edit to a closed card"))
	eventually(t, "acknowledged", func() bool { return f.lastOffset() == int64(updSeq)+1 })
	if n := len(d.list()); n != 1 {
		t.Fatal("a reply to a closed card became a turn")
	}

	f.push(bizMsgUpd(2, 73, 73, "Alex", "and Friday?", "owner"))
	_, id = draftCard(t, i, f, d, 2, "Friday is fine.")
	f.push(cardReplyUpd(502, id, "!regen say no politely"))
	in := d.await(t, 3)
	if !strings.Contains(in.Text, "instruction for this draft: say no politely") || !strings.Contains(in.Context, "and Friday?") {
		t.Fatalf("!regen draft: %+v", in)
	}
	answer(t, i, in, "Friday does not work, sorry.")
	if !strings.Contains(text(f.lastCard(t)), "Friday does not work") {
		t.Fatalf("regenerated card: %v", f.lastCard(t))
	}
	if e := f.lastEdit(); e["message_id"] != float64(id) || !strings.Contains(text(e), "Superseded") {
		t.Fatalf("old card not superseded: %v", e)
	}
	card, id = f.lastCard(t), cardMsgID(t, i, 73)
	f.push(pressUpd(42, 42, id, dataFor(t, card, "Regenerate")))
	in = d.await(t, 4)
	if strings.Contains(in.Text, "instruction for this draft") || in.MsgID == d.list()[2].MsgID || !strings.Contains(in.Context, "and Friday?") {
		t.Fatalf("Regenerate button draft: %+v", in)
	}
	card, id = draftCard(t, i, f, d, 4, "Third try")
	f.push(pressUpd(42, 42, id, dataFor(t, card, "Skip")))
	eventually(t, "skip", func() bool { return cardState(i, 73) == stClosed })
	if e := f.lastEdit(); !strings.Contains(text(e), "Skipped") {
		t.Fatalf("skipped card: %v", e)
	} else if labels, _ := buttons(e); len(labels) != 0 {
		t.Fatalf("skipped card keeps buttons: %v", labels)
	}
}

// A "no reply needed" answer lands on the card as a note, without Send.
func TestSecretaryNoReplyNote(t *testing.T) {
	i, f := bizFixture(t, "")
	d := &drafter{}
	run(t, i, d.accept)
	f.push(bizMsgUpd(1, 73, 73, "Alex", "👍", "owner"))
	draftCard(t, i, f, d, 1, "NO REPLY: a thumbs-up needs no answer")
	card := f.lastCard(t)
	if labels, _ := buttons(card); !slices.Equal(labels, []string{"Regenerate", "Skip"}) || !strings.Contains(text(card), "No reply suggested: a thumbs-up needs no answer") {
		t.Fatalf("no-reply card: %v %v", text(card), labels)
	}
}

// (f) The owner's own message marks the card stale, drops a waiting burst,
// pauses drafting for that chat and is kept as context.
func TestSecretaryOwnerMessageStalesAndPauses(t *testing.T) {
	i, f := bizFixture(t, "")
	d := &drafter{}
	run(t, i, d.accept)
	f.push(bizMsgUpd(1, 73, 73, "Alex", "hi", "owner"))
	draftCard(t, i, f, d, 1, "Hello!")
	f.push(bizMsgUpd(2, 73, 73, "Alex", "ping", "owner"), bizMsgUpd(3, 73, 42, "Owner", "Hey Alex, on it", "owner"))
	eventually(t, "stale card", func() bool { return cardState(i, 73) == stStale })
	e := f.lastEdit()
	if labels, _ := buttons(e); slices.Contains(labels, "Send") || !strings.Contains(text(e), "replied in the chat yourself") {
		t.Fatalf("stale card: %v", e)
	}
	f.push(bizMsgUpd(4, 73, 73, "Alex", "great", "owner"))
	time.Sleep(4 * i.secQuiet)
	if n := len(d.list()); n != 1 {
		t.Fatalf("drafted during the pause or from the dropped burst: %d turns", n)
	}
	// After the pause, a new burst carries the owner's message as context.
	i.sec.mu.Lock()
	i.sec.st.Chats[chatKey{42, 73}].Paused = time.Time{}
	i.sec.mu.Unlock()
	f.push(bizMsgUpd(5, 73, 73, "Alex", "still there?", "owner"))
	in := d.await(t, 2)
	if !strings.Contains(in.Context, "Account owner: Hey Alex, on it") || strings.Contains(in.Context, "MESSAGES TO ANSWER\n...\nhi") {
		t.Fatalf("owner's message not used as context: %q", in.Context)
	}
}

// (g) An edited or deleted contact message makes its draft stale.
func TestSecretaryEditAndDeleteMakeStale(t *testing.T) {
	i, f := bizFixture(t, "")
	d := &drafter{}
	run(t, i, d.accept)
	f.push(bizMsgUpd(1, 73, 73, "Alex", "hi", "owner"))
	draftCard(t, i, f, d, 1, "Hello!")
	edited := bizMsgUpd(1, 73, 73, "Alex", "hi, never mind", "owner")
	edited["edited_business_message"] = edited["business_message"]
	delete(edited, "business_message")
	f.push(edited)
	eventually(t, "stale after edit", func() bool { return cardState(i, 73) == stStale })
	if !strings.Contains(text(f.lastEdit()), "edited a message") {
		t.Fatalf("edit reason missing: %v", f.lastEdit())
	}
	f.push(bizMsgUpd(1, 75, 75, "Kim", "yo", "owner"))
	draftCard(t, i, f, d, 2, "Yo Kim")
	f.push(map[string]any{"update_id": nextUpd(), "deleted_business_messages": map[string]any{"business_connection_id": "owner", "chat": map[string]any{"id": 75, "type": "private"}, "message_ids": []int{1}}})
	eventually(t, "stale after delete", func() bool { return cardState(i, 75) == stStale })
	if !strings.Contains(text(f.lastEdit()), "deleted") {
		t.Fatalf("delete reason missing: %v", f.lastEdit())
	}
}

// (h) Pending drafts survive a restart in a private file; cards expire.
func TestSecretaryRestartAndExpiry(t *testing.T) {
	state := filepath.Join(t.TempDir(), "telegram-secretary.json")
	i, f := bizFixture(t, state)
	d := &drafter{}
	stop := run(t, i, d.accept)
	f.push(bizMsgUpd(1, 73, 73, "Alex", "hi", "owner"))
	card, id := draftCard(t, i, f, d, 1, "Hello!")
	stop()
	if info, err := os.Stat(state); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("state file: %v %v", info, err)
	}
	j := bizIface(t, f, state) // a new process on the same state
	run(t, j, d.accept)
	f.push(pressUpd(42, 42, id, dataFor(t, card, "Send")))
	f.awaitAnswers(t, 1)
	if _, contact, _, _ := f.snapshot(); len(contact) != 1 || contact[0]["text"] != "Hello!" {
		t.Fatalf("pending draft lost on restart: %v", contact)
	}

	j.secExpiry = 50 * time.Millisecond
	f.push(bizMsgUpd(1, 76, 76, "Lee", "hey", "owner"))
	card, id = draftCard(t, j, f, d, 2, "Hey Lee")
	eventually(t, "expiry", func() bool { return cardState(j, 76) == stClosed })
	if e := f.lastEdit(); !strings.Contains(text(e), "Expired") {
		t.Fatalf("expired card: %v", e)
	}
	f.push(pressUpd(42, 42, id, dataFor(t, card, "Send")))
	f.awaitAnswers(t, 2)
	if _, contact, _, _ := f.snapshot(); len(contact) != 1 {
		t.Fatal("an expired draft was sent")
	}
}

// (h) A new burst's draft supersedes the older pending card.
func TestSecretarySupersede(t *testing.T) {
	i, f := bizFixture(t, "")
	d := &drafter{}
	run(t, i, d.accept)
	f.push(bizMsgUpd(1, 73, 73, "Alex", "hi", "owner"))
	first, firstID := draftCard(t, i, f, d, 1, "Hello!")
	f.push(bizMsgUpd(2, 73, 73, "Alex", "also, the invoice?", "owner"))
	in := d.await(t, 2)
	if !strings.Contains(in.Context, "hi\nalso, the invoice?") {
		t.Fatalf("new burst does not cover the unanswered messages: %q", in.Context)
	}
	answer(t, i, in, "Hello! Invoice is coming.")
	if e := f.lastEdit(); e["message_id"] != float64(firstID) || !strings.Contains(text(e), "Superseded") {
		t.Fatalf("old card not superseded: %v", e)
	}
	f.push(pressUpd(42, 42, firstID, dataFor(t, first, "Send")))
	f.awaitAnswers(t, 1)
	if _, contact, _, _ := f.snapshot(); len(contact) != 0 {
		t.Fatal("a superseded card was sent")
	}
}

// (i) business_connection updates are cached, a changed connection ID is
// followed, and foreign or disabled connections are ignored.
func TestSecretaryConnections(t *testing.T) {
	i, f := bizFixture(t, "")
	d := &drafter{}
	run(t, i, d.accept)
	f.push(bizMsgUpd(1, 73, 73, "Alex", "x", "foreign"), bizMsgUpd(2, 74, 74, "Pat", "x", "disabled"),
		map[string]any{"update_id": nextUpd(), "business_connection": bizConnJSON("foreign", 88, true, true)},
		map[string]any{"update_id": nextUpd(), "business_connection": bizConnJSON("owner2", 42, true, true)},
		bizMsgUpd(3, 73, 73, "Alex", "hi", "owner2"))
	in := d.await(t, 1)
	time.Sleep(3 * i.secQuiet)
	f.mu.Lock()
	gets := f.connGets
	f.mu.Unlock()
	if in.Conv.Thread != "biz73" || len(d.list()) != 1 || gets != 2 {
		t.Fatalf("connections: turns=%d getBusinessConnection calls=%d %+v", len(d.list()), gets, in)
	}
	card, id := draftCard(t, i, f, d, 1, "Hi")
	f.push(map[string]any{"update_id": nextUpd(), "business_connection": bizConnJSON("owner3", 42, true, true)})
	eventually(t, "new connection cached", func() bool {
		i.sec.mu.Lock()
		defer i.sec.mu.Unlock()
		return i.sec.st.Latest[42] == "owner3"
	})
	f.push(pressUpd(42, 42, id, dataFor(t, card, "Send")))
	f.awaitAnswers(t, 1)
	if _, contact, _, _ := f.snapshot(); len(contact) != 1 || contact[0]["business_connection_id"] != "owner3" {
		t.Fatalf("send did not follow the new connection: %v", contact)
	}
	// The owner disconnects the bot: Send is refused.
	f.push(bizMsgUpd(4, 73, 73, "Alex", "one more", "owner3"))
	card, id = draftCard(t, i, f, d, 2, "Sure")
	f.push(map[string]any{"update_id": nextUpd(), "business_connection": bizConnJSON("owner3", 42, false, true)})
	eventually(t, "connection disabled", func() bool {
		i.sec.mu.Lock()
		defer i.sec.mu.Unlock()
		return i.sec.st.Latest[42] == ""
	})
	f.push(pressUpd(42, 42, id, dataFor(t, card, "Send")))
	f.awaitAnswers(t, 2)
	if _, contact, _, _ := f.snapshot(); len(contact) != 1 {
		t.Fatal("sent over a disabled connection")
	}
	if e := f.lastEdit(); !strings.Contains(text(e), "does not allow the bot to reply") {
		t.Fatalf("refused send left the card unexplained: %v", e)
	} else if labels, _ := buttons(e); slices.Contains(labels, "Send") {
		t.Fatalf("card keeps Send on a disabled connection: %v", labels)
	}
}

// New derives the state file next to the upload directory and the
// default timings, so production cards survive a restart.
func TestSecretaryDefaultsThroughNew(t *testing.T) {
	data := t.TempDir()
	i, err := New(Options{Token: token, BotUsername: botName, UploadDir: filepath.Join(data, "uploads", "telegram")})
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(data, "uploads", "telegram-secretary.json"); i.sec.path != want {
		t.Fatalf("state path %q, want %q", i.sec.path, want)
	}
	if i.secQuiet != 60*time.Second || i.secPause != 30*time.Minute || i.secExpiry != 24*time.Hour || i.secTick != time.Second {
		t.Fatalf("defaults: quiet=%s pause=%s expiry=%s tick=%s", i.secQuiet, i.secPause, i.secExpiry, i.secTick)
	}
	i.sec.st.Chats[chatKey{42, 73}] = &bizChat{Owner: 42, Card: &bizDraft{ID: "d", State: stSending, Card: 5}}
	if err := i.sec.save(); err != nil {
		t.Fatal(err)
	}
	j, err := New(Options{Token: token, BotUsername: botName, UploadDir: filepath.Join(data, "uploads", "telegram"), SecretaryQuiet: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if d := j.sec.st.Chats[chatKey{42, 73}].Card; d == nil || d.State != stUnknown || j.secQuiet != time.Second {
		t.Fatalf("restart did not keep the card or mark a mid-send unknown: %+v", d)
	}
}

// (k) A biz thread never produces a plain DM post, a reaction, typing or
// a file send; notices and failures land on the card; non-text is ignored.
func TestSecretaryBizThreadNeverPostsPlainly(t *testing.T) {
	i, f := bizFixture(t, "")
	d := &drafter{}
	run(t, i, d.accept)
	photo := bizMsgUpd(9, 73, 73, "Alex", "", "owner")
	delete(photo["business_message"].(map[string]any), "text")
	photo["business_message"].(map[string]any)["photo"] = []any{map[string]any{"file_id": "p", "file_unique_id": "p", "width": 1, "height": 1}}
	f.push(photo)
	time.Sleep(3 * i.secQuiet)
	if len(d.list()) != 0 {
		t.Fatal("a non-text contact message was drafted")
	}
	f.push(bizMsgUpd(1, 73, 73, "Alex", "hi", "owner"))
	in := d.await(t, 1)
	ctx := context.Background()
	file := filepath.Join(t.TempDir(), "x.txt")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, out := range []core.Outbound{
		{Conv: in.Conv, ReplyTo: in.MsgID, Text: "Queued — starting when a slot frees. — heimdall"},
		{Conv: in.Conv, ReplyTo: in.MsgID, Text: "Job draft card", Formatted: true},
		{Conv: in.Conv, ReplyTo: in.MsgID, TurnID: 7, File: &core.File{Path: file, Name: "x.txt"}},
		{Conv: in.Conv, ReplyTo: "biz:73:nope.1", TurnID: 7, Formatted: true, Text: "stray"},
		{Conv: in.Conv, TurnID: 7, Formatted: true, Text: "no ref"},
	} {
		if err := i.Send(ctx, out); err != nil {
			t.Fatal(err)
		}
	}
	// Nothing reaches the owner as a plain post: drafts never propose jobs
	// (core.OriginSecretary), and queue chatter, files and strays stay out.
	if cards, _, _, _ := f.snapshot(); len(cards) != 0 || f.called("sendDocument") || f.called("sendPhoto") {
		t.Fatalf("biz output posted plainly: %v", cards)
	}
	f.mu.Lock()
	f.cards = nil
	f.mu.Unlock()
	if err := i.Send(ctx, core.Outbound{Conv: in.Conv, ReplyTo: in.MsgID, TurnID: 7, Text: "⚠ codex could not finish this: boom.", Reactions: []core.Reaction{{MsgID: "1", Emoji: "👍"}}}); err != nil {
		t.Fatal(err)
	}
	card := f.lastCard(t)
	f.mu.Lock()
	reacts := f.reacts
	f.mu.Unlock()
	if labels, _ := buttons(card); !strings.Contains(text(card), "No draft: ⚠ codex could not finish this") || !slices.Equal(labels, []string{"Regenerate", "Skip"}) || reacts != 0 {
		t.Fatalf("failure card: %v %v reacts=%d", text(card), labels, reacts)
	}
	i.Typing(ctx, in.Conv)
	f.mu.Lock()
	actions := len(f.actions)
	f.mu.Unlock()
	if actions != 0 {
		t.Fatal("typing shown for a biz thread")
	}
	// A restart notice (no turn ID) for a draft in progress lands on its card.
	f.push(bizMsgUpd(2, 77, 77, "Sam", "yo", "owner"))
	in2 := d.await(t, 2)
	if err := i.Send(ctx, core.Outbound{Conv: in2.Conv, ReplyTo: in2.MsgID, Text: "⚠ Heimdall restarted while codex was working on this (1 message(s)). The turn was not re-run; resend if still needed.\n— heimdall"}); err != nil {
		t.Fatal(err)
	}
	if cardState(i, 77) != stFailed {
		t.Fatalf("restart notice did not land on a card: %s", cardState(i, 77))
	}
	// An ordinary owner DM reply is unaffected.
	if err := i.Send(ctx, core.Outbound{Conv: core.ConvKey{Interface: "telegram", Chat: "42"}, Text: "plain"}); err != nil {
		t.Fatal(err)
	}
	if c := f.lastCard(t); c["text"] != "plain" || c["reply_markup"] != nil {
		t.Fatalf("owner DM reply changed: %v", c)
	}
}

// A card and its outgoing text fit one Telegram message: the incoming
// text is clipped first; a draft that cannot fit loses Send.
func TestSecretaryCardLength(t *testing.T) {
	i, f := bizFixture(t, "")
	d := &drafter{}
	run(t, i, d.accept)
	f.push(bizMsgUpd(1, 73, 73, "Alex", strings.Repeat("long question ", 400), "owner"))
	draftCard(t, i, f, d, 1, strings.Repeat("a", 3900))
	card := f.lastCard(t)
	if units(text(card)) > maxText || !strings.Contains(text(card), strings.Repeat("a", 3900)) {
		t.Fatalf("card does not fit or lost the draft: %d units", units(text(card)))
	} else if labels, _ := buttons(card); !slices.Contains(labels, "Send") {
		t.Fatalf("fitting draft lost Send: %v", labels)
	}
	f.push(bizMsgUpd(1, 74, 74, "Pat", "q", "owner"))
	draftCard(t, i, f, d, 2, strings.Repeat("b", 5000))
	card = f.lastCard(t)
	labels, _ := buttons(card)
	if units(text(card)) > maxText || slices.Contains(labels, "Send") || !slices.Contains(labels, "Regenerate") || !strings.Contains(text(card), "Too long") {
		t.Fatalf("over-long draft card: %v units=%d\n%s", labels, units(text(card)), text(card)[len(text(card))-300:])
	}
}

// The state never grows past its bounds.
func TestSecretaryStateBounded(t *testing.T) {
	s := newSecretary(filepath.Join(t.TempDir(), "s.json"), func(string, ...any) {})
	ch := &bizChat{}
	for k := range historyKeep + 10 {
		ch.record(bizMsg{ID: int64(k), Who: "contact", Text: "x"})
	}
	if len(ch.Hist) != historyKeep {
		t.Fatalf("history %d", len(ch.Hist))
	}
	for k := range chatsKeep + 10 {
		s.st.Chats[chatKey{42, int64(k)}] = &bizChat{Seen: time.Unix(int64(k), 0)}
	}
	for k := range cardsKeep + 10 {
		s.st.Cards[cardKey(42, int64(k))] = 1
	}
	if err := s.save(); err != nil {
		t.Fatal(err)
	}
	if len(s.st.Chats) != chatsKeep || len(s.st.Cards) != cardsKeep || s.st.Chats[chatKey{42, 0}] != nil || s.st.Chats[chatKey{42, chatsKeep + 9}] == nil {
		t.Fatalf("bounds: chats=%d cards=%d", len(s.st.Chats), len(s.st.Cards))
	}
	var back secState
	b, _ := os.ReadFile(s.path)
	if err := json.Unmarshal(b, &back); err != nil || len(back.Chats) != chatsKeep {
		t.Fatalf("state file unreadable: %v", err)
	}
}

// The owner typing only the bot's name in the contact's chat (live
// 2026-12-04, the old inline-picker habit) asks for a draft now: it is not
// his reply, does not pause the chat, and skips the quiet gap.
func TestSecretaryBotNameFromOwnerDraftsNow(t *testing.T) {
	i, f := bizFixture(t, "")
	i.secQuiet = time.Hour
	d := &drafter{}
	run(t, i, d.accept)
	f.push(bizMsgUpd(1, 73, 73, "Alex", "hi", "owner"))
	time.Sleep(100 * time.Millisecond)
	if len(d.list()) != 0 {
		t.Fatal("drafted before the quiet gap")
	}
	f.push(bizMsgUpd(2, 73, 42, "Sergey", " @"+strings.ToLower(botName)+" ", "owner"))
	in := d.await(t, 1)
	if !strings.Contains(in.Context, "hi") {
		t.Fatalf("draft lacks the contact's message: %q", in.Context)
	}
	i.sec.mu.Lock()
	ch := i.sec.st.Chats[chatKey{42, 73}]
	paused, hist := ch.Paused, len(ch.Hist)
	i.sec.mu.Unlock()
	if !paused.IsZero() || hist != 1 {
		t.Fatalf("bot name counted as the owner's reply: paused=%v history=%d", paused, hist)
	}
}

// Two approved owners who share a contact keep separate chats and drafts.
func TestSecretaryChatsKeyedByOwner(t *testing.T) {
	i, f := bizFixture(t, "")
	f.conns["owner2"] = bizConnJSON("owner2", 43, true, true)
	i.opt.Access = &core.Access{Owners: map[string]bool{"telegram:42": true, "telegram:43": true}}
	d := &drafter{}
	run(t, i, d.accept)
	f.push(bizMsgUpd(1, 73, 73, "Alex", "hi 42", "owner"))
	f.push(bizMsgUpd(1, 73, 73, "Alex", "hi 43", "owner2"))
	d.await(t, 2)
	chats := map[string]bool{}
	for _, in := range d.list() {
		chats[in.Conv.Chat+"/"+in.Conv.Thread] = true
		if in.Origin != core.OriginSecretary {
			t.Fatalf("draft origin %q", in.Origin)
		}
	}
	if !chats["42/biz73"] || !chats["43/biz73"] {
		t.Fatalf("draft conversations %v", chats)
	}
	i.sec.mu.Lock()
	a, b := i.sec.st.Chats[chatKey{42, 73}], i.sec.st.Chats[chatKey{43, 73}]
	i.sec.mu.Unlock()
	if a == nil || b == nil || a == b || a.Owner != 42 || b.Owner != 43 || a.Hist[0].Text != "hi 42" || b.Hist[0].Text != "hi 43" {
		t.Fatalf("chats collided: %+v %+v", a, b)
	}
}

// State written before chats were keyed by owner is migrated on load.
func TestSecretaryLegacyStateMigrates(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.json")
	if err := os.WriteFile(path, []byte(`{"chats":{"73":{"owner":42,"name":"Alex","seen":"2026-12-01T00:00:00Z"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	s := newSecretary(path, func(string, ...any) {})
	if ch := s.st.Chats[chatKey{42, 73}]; ch == nil || ch.Name != "Alex" || len(s.st.Chats) != 1 {
		t.Fatalf("legacy chat not migrated: %+v", s.st.Chats)
	}
	if err := s.save(); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(path); !strings.Contains(string(b), `"42:73"`) {
		t.Fatalf("state not rewritten with owner keys: %s", b)
	}
}

// A draft saved as drafting but never handed to the router (Heimdall
// stopped in between) is offered again under the same message ID, which the
// router deduplicates; a submitted one is not.
func TestSecretaryResubmitsUnsubmittedDraft(t *testing.T) {
	state := filepath.Join(t.TempDir(), "telegram-secretary.json")
	f := &bizAPI{fakeAPI: newFakeAPI(t)}
	s := newSecretary(state, func(string, ...any) {})
	now := time.Now()
	hist := []bizMsg{{ID: 1, Who: "contact", Text: "hi"}}
	s.st.Chats[chatKey{42, 73}] = &bizChat{Owner: 42, Conn: "owner", Name: "Alex", Seen: now, Hist: hist,
		Next: &bizDraft{ID: "d1", Gen: 1, State: stDrafting, Started: now, Msgs: []int64{1}, Incoming: "hi"}}
	s.st.Chats[chatKey{42, 74}] = &bizChat{Owner: 42, Conn: "owner", Name: "Sam", Seen: now, Hist: hist,
		Next: &bizDraft{ID: "d2", Gen: 1, State: stDrafting, Started: now, Msgs: []int64{1}, Incoming: "hi", Submitted: true}}
	if err := s.save(); err != nil {
		t.Fatal(err)
	}
	i := bizIface(t, f, state)
	d := &drafter{}
	run(t, i, d.accept)
	in := d.await(t, 1)
	time.Sleep(10 * i.secTick)
	if got := d.list(); len(got) != 1 || in.MsgID != "biz:73:d1.1" || in.Origin != core.OriginSecretary {
		t.Fatalf("resubmitted drafts: %+v", got)
	}
	i.sec.mu.Lock()
	n := i.sec.st.Chats[chatKey{42, 73}].Next
	i.sec.mu.Unlock()
	if n == nil || !n.Submitted || n.Gen != 1 || n.State != stDrafting {
		t.Fatalf("resubmitted draft state: %+v", n)
	}
}
