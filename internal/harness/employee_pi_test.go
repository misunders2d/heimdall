package harness

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestEmployeeAccessOnlySnapshot(t *testing.T) {
	dir := t.TempDir()
	now := time.Now()
	auth := employeeAccess{Type: "oauth", Access: "synthetic-access", Refresh: "NEVER_HAND_OFF", Expires: now.Add(time.Hour).UnixMilli(), AccountID: "synthetic-account"}
	raw, _ := json.Marshal(map[string]employeeAccess{"openai-codex": auth})
	os.WriteFile(filepath.Join(dir, "auth.json"), raw, 0600)
	os.WriteFile(filepath.Join(dir, "settings.json"), []byte(`{"defaultProvider":"openai-codex","defaultModel":"fixture","defaultThinkingLevel":"high","packages":["owner-memory"],"extensions":["owner-tools"],"modelThinkingLevels":{"openai-codex/fixture":"xhigh"}}`), 0600)
	got, settings, err := employeePiSnapshot(dir, now)
	if err != nil {
		t.Fatal(err)
	}
	encoded, _ := json.Marshal(map[string]any{"auth": got, "settings": settings})
	if got.Refresh != "" || strings.Contains(string(encoded), "NEVER_HAND_OFF") || strings.Contains(string(encoded), "owner-memory") || strings.Contains(string(encoded), "owner-tools") || got.Expires != now.Add(30*time.Minute).UnixMilli() {
		t.Fatal("owner credential/config escaped filter")
	}
	if settings["defaultModel"] != "fixture" || settings["defaultThinkingLevel"] != "high" || settings["modelThinkingLevels"] == nil {
		t.Fatal("model preference lost")
	}
	after, _ := os.ReadFile(filepath.Join(dir, "auth.json"))
	if string(after) != string(raw) {
		t.Fatal("owner auth mutated")
	}
	auth.Expires = now.Add(time.Minute).UnixMilli()
	raw, _ = json.Marshal(map[string]employeeAccess{"openai-codex": auth})
	os.WriteFile(filepath.Join(dir, "auth.json"), raw, 0600)
	if _, _, err = employeePiSnapshot(dir, now); err == nil {
		t.Fatal("near expiry handed off")
	}
}

func TestEmployeePiMCPConfig(t *testing.T) {
	raw, err := json.Marshal(employeePiMCP(engineServers))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"Authorization":"Bearer CALLER_ACCESS_M"`) ||
		!strings.Contains(string(raw), mellanniMCPURL) ||
		strings.Contains(string(raw), "oauth") {
		t.Fatal("invalid native Pi config")
	}
}
