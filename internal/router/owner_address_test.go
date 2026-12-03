package router

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/misunders2d/heimdall/internal/core"
)

func TestOwnerAddressed(t *testing.T) {
	const owner, name = "UOWNER", "Sergey Example"
	for _, tc := range []struct {
		text string
		want bool
	}{
		// Not addressed: untagged, generic, passing references, someone else.
		{"Do we have the updated pricing for the Q1 order?", false},
		{"Hey team, does anyone know when the shipment lands?", false},
		{"I spoke with Sergey yesterday, is the launch still on?", false},
		{"Can you ask Sergey about the launch?", false},
		{"Did you talk to Sergey?", false},
		{"Sergey's deck is ready?", false},
		{"Sergey said the launch moved, when is it?", false},
		{"Sergeyev will know, right?", false},
		{"<@UAVA> can you send Sergey the file?", false},
		{"<@UAVA> what did <@UOWNER> decide about pricing?", false},
		{"Can you ask <@UOWNER> about the launch tomorrow?", false},
		{"did you ask <@UOWNER>?", false},
		{"can you check this <@UOWNER>?", false},
		{"Ava, Sergey, and Tom are out", false},
		{"Ava, Sergey, and Tom are out?", false},
		{"Quick one, Sergey, is pricing final?", false},
		{"> Sergey, can you check this?\nAny update here?", false},
		{"> <@UOWNER> when do we launch?\nSame question from me", false},
		{"Run `Sergey, check` in the shell?", false},
		{">>> Header line\nSergey, can you check this?", false},
		{"Sergey-led review is done?", false},
		{"", false},
		// Addressed: Slack mention or the first name as a direct address.
		{"<@UOWNER> what is the launch date?", true},
		{"<@UOWNER|sergey> when do we launch?", true},
		{"What is the launch date? <@UOWNER>", true},
		{"<@UAVA> <@UOWNER> thoughts on the price?", true},
		{"<@UAVA>, <@UOWNER> thoughts on the price?", true},
		{"Sergey, what is the launch date?", true},
		{"sergey - when do we launch?", true},
		{"Sergey — when do we launch?", true},
		{"Hi Sergey can you confirm the launch date?", true},
		{"Hey @Sergey, any news on pricing?", true},
		{"What is the launch date, Sergey?", true},
		{"What is the launch date, <@UOWNER>?", true},
		{"Thanks for the deck. Sergey, is pricing final?", true},
		{"Sergey?", true},
		{"> old notes\nSergey, any update?", true},
	} {
		if got := ownerAddressed(tc.text, owner, name); got != tc.want {
			t.Errorf("ownerAddressed(%q) = %t, want %t", tc.text, got, tc.want)
		}
	}
	// Without a usable name only the Slack mention addresses the owner.
	if ownerAddressed("Sergey, when?", owner, "") || !ownerAddressed("<@UOWNER> when?", owner, "") {
		t.Error("an empty owner name must leave only the mention")
	}
}

// TestSlackAnswerWatchRequiresOwnerAddress checks admission itself: a shared
// answer watch admits no commitment for a post that does not address the
// owner, while 1:1 DMs and work watches keep their existing coverage.
func TestSlackAnswerWatchRequiresOwnerAddress(t *testing.T) {
	owner := core.SlackPrincipal("boss@example.com", "T1", "Sergey Example")
	owner.SlackUserID = "UOWNER"
	requester := core.SlackPrincipal("riley@example.test", "T1", "Riley Example")
	requester.SlackUserID = "URILEY"
	answer := core.SlackWatch{Mode: core.SlackWatchAnswer, Revision: 1}
	work := core.SlackWatch{Mode: core.SlackWatchWork, Rule: "Update listing images.", Revision: 1}
	for _, tc := range []struct {
		name, chat, text, context string
		watch                     core.SlackWatch
		private, want             bool
	}{
		{name: "untagged colleague question", chat: "C1", text: "Do we have the updated pricing for the Q1 order?", watch: answer},
		{name: "group DM untagged question", chat: "G1", text: "Any update on the shipment?", watch: answer},
		{name: "passing reference", chat: "C1", text: "Can you ask Sergey about the launch?", watch: answer},
		{name: "question to someone else", chat: "C1", text: "<@UAVA> what did Sergey decide?", watch: answer},
		{name: "quoted address", chat: "C1", text: "> Sergey, can you check this?\nAny update?", watch: answer},
		{name: "forwarded address", chat: "C1", text: "Any thoughts?", context: "Sergey, can you check this?", watch: answer},
		{name: "tagged question", chat: "C1", text: "<@UOWNER> what is the launch date?", watch: answer, want: true},
		{name: "named question", chat: "C1", text: "Sergey, what is the launch date?", watch: answer, want: true},
		{name: "named after comma", chat: "G1", text: "What is the launch date, Sergey?", watch: answer, want: true},
		{name: "1:1 DM untagged question", chat: "D1", text: "What is the launch date?", watch: answer, private: true, want: true},
		{name: "untagged work request", chat: "C2", text: "Please update the hero image on the listing.", watch: work, want: true},
		{name: "untagged work question", chat: "C2", text: "Which hero image is live?", watch: work, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, rt := workEnvWithInterface(t, func(f *fakeIface) Interface {
				return slackWatchTestIface{namedFakeIface{f, "slack"}, owner, tc.watch, nil}
			})
			ref := tc.watch.Ref()
			in := core.Inbound{
				Conv:  core.ConvKey{Interface: "slack", Chat: tc.chat, Thread: "100.000001"},
				MsgID: "100.000002", From: requester, Origin: core.OriginLive, Text: tc.text,
				Context: tc.context, Private: tc.private, At: time.Now(), ConversationWork: &ref,
				OAuthInstallation: "sl_user_UBOT",
			}
			if err := e.r.admitConversationWork(context.Background(), in); err != nil {
				t.Fatal(err)
			}
			views, err := rt.Views()
			if err != nil {
				t.Fatal(err)
			}
			if got := len(views) == 1; got != tc.want || len(views) > 1 {
				t.Fatalf("admitted %d commitments, want admitted=%t", len(views), tc.want)
			}
		})
	}
}

// TestSlackWorkBriefBranches: a work watch may answer on the owner's behalf
// only when the post addresses the owner; otherwise it may only deliver
// concrete work allowed by the rule.
func TestSlackWorkBriefBranches(t *testing.T) {
	requester := core.SlackPrincipal("riley@example.test", "T1", "Riley Example")
	requester.SlackUserID = "URILEY"
	in := core.Inbound{From: requester}
	const rule = "Update listing images."
	for _, tc := range []struct {
		text      string
		want, not []string
	}{
		{
			text: "Sergey, which hero image is live?",
			want: []string{"answer only when you can substantiate it with strong evidence", "already handled, return SILENT", rule},
			not:  []string{"does not address the owner"},
		},
		{
			text: "Which hero image is live?",
			want: []string{"does not address the owner directly, so do not answer questions", "concrete deliverable allowed by the rule", "already handled, return SILENT", rule},
			not:  []string{"substantiate"},
		},
	} {
		brief := slackWorkBrief(in, rule, ownerAddressed(tc.text, "UOWNER", "Sergey Example"), "ctx", "post")
		for _, w := range tc.want {
			if !strings.Contains(brief, w) {
				t.Errorf("%q: brief lacks %q", tc.text, w)
			}
		}
		for _, n := range tc.not {
			if strings.Contains(brief, n) {
				t.Errorf("%q: brief contains %q", tc.text, n)
			}
		}
	}
}
