package harness

import (
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"
)

// The Pi context extension must never break the provider's prompt cache
// (owner, 2026-12-06: "cache miss is unacceptable"): it adds turn context to
// a request-local copy of the transcript only, never edits the system
// prompt or messages[0], and never forgets remembered contexts at a run
// start (that changed earlier messages on the next request). Room is
// reclaimed only on Pi's confirmed compaction (session_compact).
func TestNativeContextKeepsCachePrefix(t *testing.T) {
	// Code only: the header comment names what the code must not do.
	src := regexp.MustCompile(`(?m)^\s*//.*$`).ReplaceAllString(piContextExtension, "")
	for _, banned := range []*regexp.Regexp{
		regexp.MustCompile(`before_agent_start`),
		regexp.MustCompile(`messages\s*\[\s*0\s*\]`),
		regexp.MustCompile(`systemPrompt`),
		regexp.MustCompile(`\.clear\s*\(`),
		regexp.MustCompile(`appendFileSync|writeFileSync`),
	} {
		if banned.MatchString(src) {
			t.Fatalf("native-context.ts matches %q", banned)
		}
	}
	for _, want := range []string{`pi.on("context_with_system"`, `pi.on("message_end"`, `pi.on("session_before_compact"`, `pi.on("session_compact"`, "maxEntries", "maxBytes", "<heimdall_context>"} {
		if !strings.Contains(src, want) {
			t.Fatalf("native-context.ts lacks %q", want)
		}
	}
	if n := strings.Count(src, "pi.on("); n != 4 {
		t.Fatalf("native-context.ts registers %d handlers, want 4", n)
	}
}

// TestNativeContextBehaviour runs the extension under Node as Pi drives it
// (testdata/native-context-check.mjs): contexts of messages still in the
// transcript are never evicted, identical messages keep their own
// contexts, and the caps are UTF-8 bytes, a single oversized context
// included. CI installs Node for it; elsewhere it is skipped without one.
func TestNativeContextBehaviour(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal("node is required in CI for the Pi context extension check")
		}
		t.Skip("node not installed")
	}
	out, err := exec.Command(node, "--experimental-strip-types", "testdata/native-context-check.mjs", "native-context.ts").CombinedOutput()
	if err != nil || !strings.Contains(string(out), "ok") {
		t.Fatalf("native-context.ts behaviour: %v\n%s", err, out)
	}
}
