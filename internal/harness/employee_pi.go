package harness

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"time"
)

// Owner auth is read by the root broker only. Never hand off refresh.
// The owner's existing Pi login/refresh lifecycle remains owned by Pi.
type employeeAccess struct {
	Type      string `json:"type"`
	Access    string `json:"access"`
	Refresh   string `json:"refresh"`
	Expires   int64  `json:"expires"`
	AccountID string `json:"accountId"`
}

func employeePiSnapshot(agent string, now time.Time) (employeeAccess, map[string]any, error) {
	var providers map[string]employeeAccess
	raw, err := os.ReadFile(filepath.Join(agent, "auth.json"))
	if err != nil || json.Unmarshal(raw, &providers) != nil {
		return employeeAccess{}, nil, errors.New("employee Pi: owner model access unavailable")
	}
	auth := providers["openai-codex"]
	auth.Refresh = ""
	if auth.Type != "oauth" || auth.Access == "" || auth.AccountID == "" || auth.Expires < now.Add(30*time.Minute).UnixMilli() {
		return employeeAccess{}, nil, errors.New("employee Pi: owner access token needs renewal by the owner Pi runtime")
	}
	// Local lease; provider token's cryptographic lifetime is unchanged.
	auth.Expires = now.Add(30 * time.Minute).UnixMilli()
	raw, err = os.ReadFile(filepath.Join(agent, "settings.json"))
	var owner map[string]any
	if err != nil || json.Unmarshal(raw, &owner) != nil || owner["defaultProvider"] != "openai-codex" {
		return employeeAccess{}, nil, errors.New("employee Pi: owner model settings unavailable")
	}
	settings := map[string]any{"packages": []string{}, "enableSkillCommands": false, "quietStartup": true}
	for _, k := range []string{"defaultProvider", "defaultModel", "defaultThinkingLevel", "modelThinkingLevels"} {
		if v, ok := owner[k]; ok {
			settings[k] = v
		}
	}
	return auth, settings, nil
}

func prepareEmployeePi(ctx context.Context, spec Spec, env []string, servers []employeeServer) ([]string, func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	l := spec.Launch
	if os.Getuid() != 0 || l.Cred == nil || l.Cred.Uid == 0 || l.Home == "/root" {
		return nil, nil, errors.New("employee Pi requires the root broker and a separate non-root uid")
	}
	if l.Path != SharedRoot+"/bin/pi" {
		return nil, nil, errors.New("employee Pi requires /opt/assistant/bin/pi; the root wrapper is forbidden")
	}
	auth, settings, err := employeePiSnapshot("/root/.pi/agent", time.Now())
	if err != nil {
		return nil, nil, err
	}
	// Filled root-owned through its pin, then handed over (employee_leasedir.go).
	d, err := newLeaseDir(l, employeeLeaseParents[1], "turn-")
	if err != nil {
		return nil, nil, err
	}
	defer d.close()
	dir := d.path
	cleanup := d.remove
	ok := false
	defer func() {
		if !ok {
			cleanup()
		}
	}()
	uid, gid := int(l.Cred.Uid), int(l.Cred.Gid)
	for name, value := range map[string]any{"auth.json": map[string]any{"openai-codex": auth}, "settings.json": settings, "mcp.json": employeePiMCP(servers)} {
		if err = writeEmployeeJSON(d.root, name, value, l); err != nil {
			return nil, nil, err
		}
	}
	for _, name := range []string{"AGENTS.md", "skills"} {
		if err = linkEmployee(d.root, filepath.Join(SharedRoot, name), name, uid, gid); err != nil {
			return nil, nil, err
		}
	}
	if err = d.handOver(uid, gid, 0700); err != nil {
		return nil, nil, err
	}
	env = setEnv(env, "PI_CODING_AGENT_DIR", dir)
	ok = true
	return env, cleanup, nil
}

func employeePiMCP(servers []employeeServer) map[string]any {
	catalog := map[string]any{}
	for _, s := range servers {
		catalog[s.Name] = map[string]any{
			"url": s.URL, "exposure": "direct",
			"headers": map[string]string{"Authorization": "Bearer " + s.Token},
		}
	}
	return map[string]any{"mcpServers": catalog, "autoEnableCodemode": false}
}
