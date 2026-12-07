package slack

import "testing"

// Session rules stay small: the router's worst-case budget leaves 640 bytes
// for an interface's prompt and reaction rules (router cache guard).
func TestSessionRulesBudget(t *testing.T) {
	s := &Slack{}
	if n := len(s.PromptNote()) + len(s.ReactionRule()); n > 640 {
		t.Fatalf("slack session rules %d bytes > 640", n)
	}
}
