package harness

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEmployeeTextFileConfined(t *testing.T) {
	turn, shared := t.TempDir(), t.TempDir()
	skills := filepath.Join(shared, "skills", "fixture")
	if err := os.MkdirAll(skills, 0700); err != nil {
		t.Fatal(err)
	}
	upload := filepath.Join(turn, "fixture.txt")
	guide := filepath.Join(skills, "SKILL.md")
	private := filepath.Join(t.TempDir(), "private.txt")
	for _, path := range []string{upload, guide, private} {
		if err := os.WriteFile(path, []byte("fixture text"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(private, filepath.Join(turn, "outside")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"fixture.txt", upload, guide} {
		if got, ok := employeeTextFile(path, turn, shared); !ok || got != "fixture text" {
			t.Fatal("allowed file was not readable")
		}
	}
	for _, path := range []string{private, "outside", "../private.txt", ".", filepath.Join(shared, "owner-secret.json")} {
		if _, ok := employeeTextFile(path, turn, shared); ok {
			t.Fatal("unapproved file was readable", path)
		}
	}
	req := `{"jsonrpc":"2.0","id":1,"method":"tools/list"}` + "\n" +
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"read","arguments":{"path":"fixture.txt"}}}` + "\n" +
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"write","arguments":{"path":"fixture.txt"}}}`
	var out strings.Builder
	if err := serveEmployeeRead(strings.NewReader(req), &out, turn, shared); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"readOnlyHint":true`, `"isError":false`, `"text":"fixture text"`, `"isError":true`} {
		if !strings.Contains(out.String(), want) {
			t.Fatal("unexpected read tool response", out.String())
		}
	}
}
