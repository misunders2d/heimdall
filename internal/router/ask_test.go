package router

import (
	"strings"
	"testing"
)

// ASK alone on the first line, then the question, is a wake answer: the
// question is kept as written. An empty, oversized or badly placed one is
// malformed.
func TestParseWorkAsk(t *testing.T) {
	for in, want := range map[string]string{
		"ASK\nShip it on Friday?":           "work ask: Ship it on Friday?",
		"**ASK**\n\nBlue or red?\n- blue\n": "work ask: Blue or red?\n- blue",
		"ASK":                               "malformed answer: ",
		"ASK \n \n":                         "malformed answer: ",
		"ASK Ship it on Friday?":            "malformed answer: ",
		"ASK now\nShip it?":                 "malformed answer: ",
		"Ship it?\nASK":                     "malformed answer: ",
		"ASK\n" + strings.Repeat("я", 1500): "work ask: " + strings.Repeat("я", 1500),
		"ASK\n" + strings.Repeat("я", 1501): "malformed answer: ",
	} {
		if got := parseWork(in); got != want && !(want == "malformed answer: " && strings.HasPrefix(got, want)) {
			t.Errorf("%.40q: want %.60q, got %.60q", in, want, got)
		}
	}
}
