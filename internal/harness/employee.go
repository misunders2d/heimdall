package harness

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode"

	"github.com/misunders2d/heimdall/internal/core"
)

const SharedRoot = "/opt/assistant"

// guardSharedRoot is the shared root the AGY guard admits reads in; only
// tests point it elsewhere (CI hosts have no /opt/assistant).
var guardSharedRoot = SharedRoot

// EmployeeCapable reports the engines that have an employee launch boundary.
// Listing one in employee_harnesses stays the owner's per-engine decision,
// made after its native employee validation.
func EmployeeCapable(name string) bool {
	return slices.Contains([]string{"omp", "codex", "claude", "pi", "agy"}, name)
}

// employeeHookBinary resolves the CLI for native employee readers and guards.
// Tests may point it at a separately built Heimdall binary.
var employeeHookBinary = os.Executable

// employeeServer is a business MCP endpoint and the turn's signed bearer.
type employeeServer struct{ Name, URL, Token string }

func serverTokens(servers []employeeServer) []string {
	var tokens []string
	for _, s := range servers {
		tokens = append(tokens, s.Token)
	}
	return tokens
}

// bearerValue is an Authorization bearer as text (header, JSON or log).
var bearerValue = regexp.MustCompile(`(?i)\bbearer(\s|%20|\\u0020)+[A-Za-z0-9._~+/=-]+`)

// redactBearers removes each of the turn's own tokens wherever it appears,
// then any bearer token, from a text bound for a result, a log or the store.
func redactBearers(text string, secrets []string) string {
	for _, s := range secrets {
		if len(s) >= 8 {
			text = strings.ReplaceAll(text, s, "[redacted]")
		}
	}
	return bearerValue.ReplaceAllString(text, "Bearer [redacted]")
}

func serverNames(servers []employeeServer) []string {
	names := make([]string, 0, len(servers))
	for _, s := range servers {
		names = append(names, s.Name)
	}
	return names
}

// Owner-only MCP namespaces: never reachable from an employee turn, even if
// an ambient native configuration names them.
var ownerMCP = []string{"t3", "memento", "slack", "workspace", "workspace-mcp", "workspace_cli"}

// Employee tools are an allowlist. Ambient native MCP configuration is never trusted.
// Mellanni is the only business MCP, configured with the signed Slack caller.
// lease is the turn's disposable native config directory (empty for Pi).
func employeeArgs(name string, l Launch, servers []employeeServer, lease string) ([]string, error) {
	switch name {
	case "agy":
		// The lease holds every control (access-only login, settings, the
		// PreToolUse guard, the restricted agent): without one there is no
		// employee boundary. --agent selects the lease's agent.md, whose
		// tools list is agy's own tool registry for the turn (fail-closed:
		// commands, writes, subagents and workflows do not exist, hook or
		// no hook). Never --dangerously-skip-permissions: request-review
		// asks for non-workspace reads and MCP calls, and the bridge grants
		// only the caller's approved MCP (agy.go). The workspace is the
		// turn directory (cwd) and the shared root.
		if lease == "" {
			return nil, errors.New("employee AGY needs its disposable lease; launch refused")
		}
		return []string{"--gemini-dir", lease, "--app-data-dir", agyAppDir, "--agent", agyEmployeeAgent, "--sandbox", "--include-default-customizations=false", "--disable-telemetry", "--add-dir", SharedRoot}, nil
	case "pi":
		return []string{"--no-extensions", "--extension", "builtin:mcp", "--no-builtin-tools", "--tools", "read,mcp__mellanni__*,list_mcp_resources,list_mcp_resource_templates,read_mcp_resource", "--no-prompt-templates", "--no-themes"}, nil
	case "omp":
		// OMP 19.2.1 removed --no-mcp, --exclude-tools and --no-approve
		// ("unknown flags" at start); --no-tools refuses -e guards. --tools
		// limits built-ins to read; MCP comes only from the lease mcp.json,
		// written only for approved servers (ompEmployeeSettings pins
		// discovery to it), so no approved server means no MCP. Approval
		// stays the owner default (--auto-approve): the guards decide, and
		// restricted folders still ask, which ends the turn as needs human.
		return []string{"--no-extensions", "--extension", SharedRoot + "/pi/extensions/privileged-tool-guard.ts", "--extension", SharedRoot + "/pi/extensions/admin-lifecycle-guard.ts", "--extension", SharedRoot + "/heimdall/employee-guard.ts", "--tools", "read"}, nil
	case "claude":
		executable, err := employeeHookBinary()
		if err != nil {
			return nil, err
		}
		command := "'" + strings.ReplaceAll(executable, "'", "'\\''") + "' hook employee-guard"
		deny := []string{"Read(//root/**)", "Read(/" + brokerLeaseRoot + "/**)"}
		for _, d := range employeeHomeDenied {
			deny = append(deny, "Read(/"+filepath.Join(l.Home, d)+"/**)")
		}
		for _, parent := range employeeLeaseParents {
			for _, secret := range employeeLeaseSecrets {
				deny = append(deny, "Read(/"+filepath.Join(l.Home, parent)+"/*/"+secret+")")
			}
		}
		permissions := map[string]any{"deny": deny}
		if len(servers) != 0 {
			permissions["allow"] = []string{"mcp__mellanni__*"}
		}
		settings, _ := json.Marshal(map[string]any{"disableSkillShellExecution": true, "autoMemoryEnabled": false, "permissions": permissions, "hooks": map[string]any{"PreToolUse": []any{map[string]any{"matcher": ".*", "hooks": []any{map[string]any{"type": "command", "command": command, "onFailure": "block"}}}}}})
		disallowed := "Bash,PowerShell,Edit,Write,Glob,Grep,NotebookEdit,Agent,Task"
		for _, o := range ownerMCP {
			disallowed += ",mcp__" + o
		}
		mcpConfig := `{"mcpServers":{}}`
		if len(servers) == 0 {
			disallowed += ",mcp__*"
		} else {
			if lease == "" {
				return nil, errors.New("employee Claude MCP needs its disposable config directory")
			}
			// A file, never argv: /proc/PID/cmdline is world-readable.
			mcpConfig = filepath.Join(lease, "mcp.json")
		}
		return []string{"--restricted", "--setting-sources", "", "--permission-mode", "dontAsk", "--tools", "Skill,Read,WebSearch", "--add-dir", SharedRoot, "--strict-mcp-config", "--mcp-config", mcpConfig, "--disallowedTools", disallowed, "--settings", string(settings)}, nil
	case "codex":
		args := []string{"--strict-config", "-c", `features.shell_tool=false`, "-c", `features.multi_agent_v2={enabled=false,disable_native_tools=true}`, "-c", `approval_policy="never"`, "-c", `default_permissions="employee"`, "-c", `cli_auth_credentials_store="file"`}
		// One TOML table: quoted dotted CLI path keys are treated literally by
		// Codex 0.166.0 and rejected as non-absolute paths.
		fs := codexEmployeeFS(l)
		keys := make([]string, 0, len(fs))
		for p := range fs {
			keys = append(keys, p)
		}
		slices.Sort(keys)
		entries := make([]string, 0, len(keys))
		for _, p := range keys {
			entries = append(entries, strconv.Quote(p)+"="+strconv.Quote(fs[p]))
		}
		args = append(args, "-c", "permissions.employee={network={enabled=false},filesystem={"+strings.Join(entries, ",")+"}}")

		// apps/plugins are ChatGPT connectors that ride the owner's account token.
		for _, feature := range []string{"multi_agent", "code_mode", "code_mode_only", "request_permissions_tool", "apps", "plugins", "remote_plugin", "plugin_sharing", "tool_suggest", "hooks", "memories", "computer_use", "browser_use", "browser_use_external", "image_generation", "skill_mcp_dependency_install", "goals"} {
			args = append(args, "--disable", feature)
		}
		// The single mcp_servers table comes from employeeCodexMCPArgs.
		return args, nil
	}
	return nil, errors.New("employee harness unsupported")
}

// Restrict native reads to shared skills and the isolated turn directory.
// With no write grants and approval disabled, native apply_patch cannot write.
func codexEmployeeFS(l Launch) map[string]string {
	fs := map[string]string{SharedRoot: "read"}
	if l.Dir != "" && l.Dir != l.Home {
		fs[l.Dir] = "read"
	}
	return fs
}

func employeeEnv(env []string, c Caller, servers []employeeServer) []string {
	if c.Role != core.RoleEmployee {
		return env
	}
	// Keep legacy credentials out of custom employee launches too.
	clean := env[:0:0]
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		if k == "MCP_OAUTH_DIR" || strings.HasPrefix(k, "PI_MCP_OAUTH_") ||
			strings.HasPrefix(k, "GOOGLE_") || strings.HasPrefix(k, "PI_GOOGLE_") || strings.HasPrefix(k, "HEIMDALL_GOOGLE_") || strings.HasPrefix(k, "INFISICAL_") {
			continue
		}
		clean = append(clean, kv)
	}
	env = clean
	for k, v := range map[string]string{"MEMENTO_PROCESSING": "1", "PI_RESTRICTED_EXTERNAL_USER": "1", "CLAUDE_CODE_DISABLE_AUTO_MEMORY": "1", "CLAUDE_CODE_SKIP_MODEL_ACCESS_MEMORY": "1"} {
		env = setEnv(env, k, v)
	}
	// claude.ai connectors ride the owner's subscription login: never load them.
	env = setEnv(env, "ENABLE_CLAUDEAI_MCP_SERVERS", "false")
	names, _ := json.Marshal(serverNames(servers))
	// Read by the employee guards; set by Heimdall, outside model control.
	env = setEnv(env, "HEIMDALL_EMPLOYEE_MCP", string(names))
	caps, _ := json.Marshal(c.Capabilities)
	return setEnv(env, "HEIMDALL_CALLER_CAPABILITIES", string(caps))
}

// ReadWithin resolves symlinks before accepting a native reader's path.
func ReadWithin(path string, roots ...string) bool {
	if !filepath.IsAbs(path) {
		cwd, _ := os.Getwd()
		path = filepath.Join(cwd, path)
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return false
	}
	for _, root := range roots {
		if root == "" {
			continue
		}
		real, err := filepath.EvalSymlinks(root)
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(real, resolved)
		if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// EmployeeGuard is Claude's fail-closed reader/tool hook, not a memory hook.
func EmployeeGuard(r io.Reader, w io.Writer) error {
	var in struct {
		Tool  string `json:"tool_name"`
		Input struct {
			Path string `json:"file_path"`
		} `json:"tool_input"`
	}
	dec := json.NewDecoder(io.LimitReader(r, 1<<20))
	valid := dec.Decode(&in) == nil && dec.Decode(new(any)) == io.EOF
	allow := valid && (in.Tool == "WebSearch" || in.Tool == "Skill" || in.Tool == "Read" && ReadWithin(in.Input.Path, SharedRoot, os.Getenv("HEIMDALL_TURN_DIR")) || approvedMCPTool(in.Tool, "__"))
	decision := "deny"
	if allow {
		decision = "allow"
	}
	return json.NewEncoder(w).Encode(map[string]any{"hookSpecificOutput": map[string]any{"hookEventName": "PreToolUse", "permissionDecision": decision, "permissionDecisionReason": "Employee tools and file roots are confined"}})
}

// AgyEmployeeGuard is employee AGY's PreToolUse hook (`hook
// agy-employee-guard`, wired by the lease's config/hooks.json). agy 1.5.27
// sends {"hookEventName":"PreToolUse","toolCall":{"name","args"},...} and
// takes {"decision":"allow"} or {"decision":"deny","reason":...}; an empty
// object denies. agy runs a tool whose hook fails or times out (checked on
// Contabo 2026-12-09), so the primary boundary is the lease's restricted
// agent (--agent heimdall-employee: only read_file and search_web, plus
// agy's MCP tools, exist); this guard is defense in depth. It always
// answers, and denies malformed input (duplicate keys included). Allowed:
// read_file inside the shared root or the turn directory (symlinks
// resolved), read_file of one approved server's cached tool schema in this
// turn's lease, search_web (as employee Claude's WebSearch) and
// call_mcp_tool on an approved business server. Everything else (commands,
// writes, subagents, workflows, list_resources, read_resource,
// manage_task, owner or unknown MCP, unknown tools) is denied.
func AgyEmployeeGuard(r io.Reader, w io.Writer) error {
	// The input also carries the user's last message: bounded, generously.
	raw, err := io.ReadAll(io.LimitReader(r, 8<<20+1))
	valid := err == nil && len(raw) <= 8<<20 && !jsonDuplicateKeys(raw)
	var tool string
	var args json.RawMessage
	if valid {
		// Exact keys only: encoding/json would bind "TOOLCALL" too.
		in, ok := jsonFields(raw, "hookEventName", "toolCall")
		call, called := jsonFields(in["toolCall"], "name", "args")
		event, evented := jsonField(in, "hookEventName")
		tool, _ = jsonField(call, "name")
		args = call["args"]
		valid = ok && called && evented && event == "PreToolUse" && tool != ""
	}
	out := map[string]string{"decision": "deny", "reason": "Employee tools and file roots are confined"}
	if valid && agyEmployeeAllowed(tool, args) {
		out = map[string]string{"decision": "allow"}
	}
	return json.NewEncoder(w).Encode(out)
}

// agySchemaName is one cached MCP tool schema file name.
var agySchemaName = regexp.MustCompile(`^[A-Za-z0-9_-][A-Za-z0-9_.-]{0,127}\.json$`)

func agyEmployeeAllowed(tool string, raw json.RawMessage) bool {
	switch tool {
	case "search_web":
		return true
	case "read_file":
		path, ok := agyArg(raw, "Path")
		if !ok || !filepath.IsAbs(path) {
			return false
		}
		if ReadWithin(path, guardSharedRoot, os.Getenv("HEIMDALL_TURN_DIR")) {
			return true
		}
		return agySchemaRead(path)
	case "call_mcp_tool":
		server, ok := agyArg(raw, "ServerName")
		name, named := agyArg(raw, "ToolName")
		return ok && named && name != "" && slices.Contains(approvedServers(), server)
	}
	return false
}

// agySchemaRead admits agy's read of an MCP tool's input schema or server
// instructions from its own cache before it calls the tool: exactly
// <lease>/antigravity-cli/mcp/<approved server>/<name>.json or instructions.md,
// a regular file reached through no symlink, in this turn's lease (named by
// Heimdall in the environment, never by the model). Nothing else under the cache.
func agySchemaRead(path string) bool {
	lease := os.Getenv("HEIMDALL_AGY_LEASE")
	if lease == "" || !filepath.IsAbs(lease) || filepath.Clean(lease) != lease || filepath.Clean(path) != path {
		return false
	}
	if real, err := filepath.EvalSymlinks(lease); err != nil || real != lease {
		return false
	}
	name := filepath.Base(path)
	if name != "instructions.md" && !agySchemaName.MatchString(name) {
		return false
	}
	dir := filepath.Dir(path)
	if !slices.ContainsFunc(approvedServers(), func(s string) bool { return dir == filepath.Join(lease, agyAppDir, "mcp", s) }) {
		return false
	}
	real, err := filepath.EvalSymlinks(path)
	if err != nil || real != path {
		return false
	}
	st, err := os.Lstat(path)
	return err == nil && st.Mode().IsRegular()
}

// agyArg reads one string argument by its exact key. Duplicate keys at any
// depth, including ones that differ only in case, are refused: Go keeps the
// last and matches keys case-insensitively, agy may not, so the two could
// read different values.
func agyArg(raw json.RawMessage, key string) (string, bool) {
	if jsonDuplicateKeys(raw) {
		return "", false
	}
	var args map[string]json.RawMessage
	if json.Unmarshal(raw, &args) != nil {
		return "", false
	}
	for k := range args {
		if k != key && strings.EqualFold(k, key) {
			return "", false
		}
	}
	var v string
	if json.Unmarshal(args[key], &v) != nil || v == "" {
		return "", false
	}
	return v, true
}

// jsonFields is a JSON object's fields by exact key. An object holding a
// key that matches one of names only up to case (Unicode folding, as
// encoding/json binds struct fields) is refused, as is anything not an
// object. Callers check the document with jsonDuplicateKeys first.
func jsonFields(raw json.RawMessage, names ...string) (map[string]json.RawMessage, bool) {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil || m == nil {
		return nil, false
	}
	for k := range m {
		for _, n := range names {
			if k != n && strings.EqualFold(k, n) {
				return nil, false
			}
		}
	}
	return m, true
}

// jsonField is a present string field.
func jsonField(m map[string]json.RawMessage, key string) (string, bool) {
	var v string
	raw, ok := m[key]
	return v, ok && json.Unmarshal(raw, &v) == nil && !bytes.Equal(bytes.TrimSpace(raw), []byte("null"))
}

// jsonOptionalString is a string field, "" when absent; any other type is
// refused.
func jsonOptionalString(m map[string]json.RawMessage, key string) (string, bool) {
	if _, ok := m[key]; !ok {
		return "", true
	}
	return jsonField(m, key)
}

// jsonFoldKey is a key's case-folded form: each rune the smallest of its
// Unicode simple fold orbit, as encoding/json matches keys (so "ſ", "s"
// and "S" are one key, and "K" (Kelvin) is "K").
func jsonFoldKey(key string) string {
	var b strings.Builder
	for _, r := range key {
		least := r
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			least = min(least, f)
		}
		b.WriteRune(least)
	}
	return b.String()
}

// jsonDuplicateKeys reports a JSON document with a key repeated in one
// object (compared as encoding/json matches keys: Unicode case folding,
// jsonFoldKey), at any depth, or one that does not parse.
func jsonDuplicateKeys(raw []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(raw))
	type frame struct {
		object bool
		keys   map[string]bool
		expect bool // object: the next token is a key
	}
	var stack []*frame
	value := func() {
		if n := len(stack); n > 0 && stack[n-1].object {
			stack[n-1].expect = true
		}
	}
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return len(stack) != 0
		}
		if err != nil {
			return true
		}
		if n := len(stack); n > 0 && stack[n-1].object && stack[n-1].expect {
			key, ok := tok.(string)
			if !ok {
				if d, ok := tok.(json.Delim); ok && d == '}' {
					stack = stack[:n-1]
					value()
					continue
				}
				return true
			}
			k := jsonFoldKey(key)
			if stack[n-1].keys[k] {
				return true
			}
			stack[n-1].keys[k] = true
			stack[n-1].expect = false
			continue
		}
		switch tok {
		case json.Delim('{'):
			stack = append(stack, &frame{object: true, keys: map[string]bool{}, expect: true})
		case json.Delim('['):
			stack = append(stack, &frame{})
		case json.Delim('}'), json.Delim(']'):
			if len(stack) == 0 {
				return true
			}
			stack = stack[:len(stack)-1]
			value()
		default:
			value()
		}
	}
}

// approvedServers are the caller's business MCP servers as Heimdall listed
// them in the turn environment (never model input); only Mellanni is ever
// approvable.
func approvedServers() []string {
	var approved []string
	if json.Unmarshal([]byte(os.Getenv("HEIMDALL_EMPLOYEE_MCP")), &approved) != nil {
		return nil
	}
	return slices.DeleteFunc(approved, func(s string) bool { return s != "mellanni" })
}

// approvedMCPTool admits only tools of the caller's approved business servers,
// as Heimdall listed them in the turn environment (never model input).
// sep is the engine's separator after the server name: "__" (Claude), "_" (OMP).
func approvedMCPTool(tool, sep string) bool {
	var approved []string
	if json.Unmarshal([]byte(os.Getenv("HEIMDALL_EMPLOYEE_MCP")), &approved) != nil {
		return false
	}
	rest, ok := strings.CutPrefix(tool, "mcp__")
	if !ok {
		return false
	}
	for _, s := range approved {
		if s != "mellanni" {
			continue
		}
		if sep == "__" {
			// Claude/Codex name tools mcp__<server>__<tool>: the server
			// segment must equal the approved name exactly.
			if server, name, cut := strings.Cut(rest, "__"); cut && server == s && name != "" {
				return true
			}
			continue
		}
		// mcp__<server>_<tool> (OMP) cannot separate a server named
		// mellanni_x from mellanni; OMP loads only the lease's mcp.json
		// (ompEmployeeSettings), which names approved servers only.
		if name, cut := strings.CutPrefix(rest, s+sep); cut && name != "" {
			return true
		}
	}
	return false
}

// Inspect the native MCP catalog as the employee OS user, before any model runs.
// Config table merge semantics must not leave an ambient/renamed server enabled.
// Approved servers are fully defined here, so an ambient entry of the same
// name cannot supply their URL or credentials; every other one is disabled.
func employeeCodexMCPArgs(ctx context.Context, l Launch, approved []employeeServer) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, l.Path, "mcp", "list", "--json")
	cmd.Dir, cmd.Env = l.Dir, l.Env
	cmd.SysProcAttr = &syscall.SysProcAttr{Credential: l.Cred}
	raw, err := cmd.Output()
	if err != nil {
		return nil, errors.New("cannot inspect employee Codex MCP catalog; launch refused")
	}
	var servers []struct {
		Name string `json:"name"`
	}
	if json.Unmarshal(raw, &servers) != nil {
		return nil, errors.New("invalid employee Codex MCP catalog; launch refused")
	}
	names := []string{"t3", "memento", "slack", "workspace", "workspace-mcp"}
	for _, s := range servers {
		if s.Name == "" {
			return nil, errors.New("invalid MCP server name")
		}
		names = append(names, s.Name)
	}
	slices.Sort(names)
	names = slices.Compact(names)
	binary, err := employeeHookBinary()
	if err != nil {
		return nil, err
	}
	names = slices.DeleteFunc(names, func(n string) bool { return n == "heimdall_files" })
	entries := []string{`"heimdall_files"={enabled=true,command=` + strconv.Quote(binary) + `,args=["hook","employee-read"],env_vars=["HOME","HEIMDALL_TURN_DIR","PI_RESTRICTED_EXTERNAL_USER"]}`}

	for _, a := range approved {
		names = slices.DeleteFunc(names, func(n string) bool { return n == a.Name })
		entries = append(entries, strconv.Quote(a.Name)+"={enabled=true,url="+strconv.Quote(a.URL)+",bearer_token_env_var="+strconv.Quote(codexTokenEnv(a.Name))+"}")
	}
	for _, name := range names {
		// Missing servers need a valid dummy transport; disabled entries never connect.
		if !slices.ContainsFunc(servers, func(s struct {
			Name string `json:"name"`
		}) bool {
			return s.Name == name
		}) {
			entries = append(entries, strconv.Quote(name)+`={enabled=false,url="https://disabled.invalid/mcp"}`)
		} else {
			entries = append(entries, strconv.Quote(name)+"={enabled=false}")
		}
	}
	return []string{"-c", "mcp_servers={" + strings.Join(entries, ",") + "}"}, nil
}

// codexTokenEnv names the variable carrying one server's access-only token.
const codexTokenPrefix = "EMPLOYEE_MCP_TOKEN_"

func codexTokenEnv(server string) string {
	return codexTokenPrefix + strings.ToUpper(server)
}
