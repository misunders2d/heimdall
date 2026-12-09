package harness

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/misunders2d/heimdall/internal/core"
	_ "modernc.org/sqlite" // OMP keeps logins in its agent.db
)

// MEL-846: Claude, Codex and OMP employee turns get the same shape of access
// as employee Pi: an access-only lease of the owner's model login (never a
// refresh token) and the turn's signed Mellanni bearer, in a
// disposable 0700 directory removed when the native process exits. The model
// can read nothing there: readers are confined to /opt/assistant and the turn.

// ownerHome is where the owner's native logins live (root in production).
var ownerHome = "/root"

// employeeLeaseLimit is the model lease and employee process limit.
const employeeLeaseLimit = 25 * time.Minute

// defaultBrokerLeaseRoot is the root-owned 0710 parent for broker-confined
// leases (AGY): /run is root:root 0755 tmpfs, so no employee process can
// list, rename, swap or displace a lease path, and stale leases vanish on
// reboot. Tests may point brokerLeaseRoot at a temp dir.
const defaultBrokerLeaseRoot = "/run/heimdall-leases"

var brokerLeaseRoot = defaultBrokerLeaseRoot

// newEmployeeLease makes the disposable directory: root-owned 0700 and
// pinned while root fills it (employee_leasedir.go). AGY leases sit under
// brokerLeaseRoot (broker-controlled ancestry through launch and cleanup).
func newEmployeeLease(l Launch, engine string) (*leaseDir, error) {
	if os.Getuid() != 0 || l.Cred == nil || l.Cred.Uid == 0 || l.Home == ownerHome || l.Home == "/root" {
		return nil, errors.New("employee " + engine + " requires the root broker and a separate non-root uid")
	}
	if engine == "agy" {
		return newBrokerLeaseDir(l, brokerLeaseRoot, engine+"-")
	}
	return newLeaseDir(l, employeeLeaseParents[0], engine+"-")
}

// prepareEmployeeTurn makes an employee turn's disposable lease: Pi's agent
// directory, or every other engine's (prepareEmployeeLease). It returns the
// turn environment, extra native arguments, the lease directory (empty for
// Pi) and its cleanup, which Start runs on a failed start and Run runs as
// the process exits. A variable so lifetime tests can stand in synthetic
// leases; production never changes it.
var prepareEmployeeTurn = func(ctx context.Context, spec Spec, env []string, servers []employeeServer) ([]string, []string, string, func(), error) {
	if spec.Harness == "pi" {
		env, cleanup, err := prepareEmployeePi(ctx, spec, env, servers)
		return env, nil, "", cleanup, err
	}
	return prepareEmployeeLease(ctx, spec, env, servers)
}

// leaseUnswitched makes Start lease employee turns without a uid switch;
// only StubEmployeeLeases sets it.
var leaseUnswitched bool

// StubEmployeeLeases makes employee turns of every engine but Pi take an
// empty synthetic lease directory under dir, without the root broker or a
// uid switch, and returns the restore. Tests only (router fixtures run as
// one uid and employee AGY refuses to start without a lease); production
// never calls it.
func StubEmployeeLeases(dir string) func() {
	old, oldUnswitched := prepareEmployeeTurn, leaseUnswitched
	prepareEmployeeTurn = func(ctx context.Context, spec Spec, env []string, servers []employeeServer) ([]string, []string, string, func(), error) {
		if spec.Harness == "pi" {
			return old(ctx, spec, env, servers)
		}
		lease, err := os.MkdirTemp(dir, spec.Harness+"-")
		if err != nil {
			return nil, nil, "", nil, err
		}
		return env, nil, lease, func() { os.RemoveAll(lease) }, nil
	}
	leaseUnswitched = true
	return func() { prepareEmployeeTurn, leaseUnswitched = old, oldUnswitched }
}

// prepareEmployeeLease returns the turn environment, extra native arguments,
// the lease directory and its cleanup.
func prepareEmployeeLease(ctx context.Context, spec Spec, env []string, servers []employeeServer) ([]string, []string, string, func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, "", nil, err
	}
	l := spec.Launch
	d, err := newEmployeeLease(l, spec.Harness)
	if err != nil {
		return nil, nil, "", nil, err
	}
	defer d.close()
	cleanup := d.remove
	ok := false
	defer func() {
		if !ok {
			cleanup()
		}
	}()
	var args []string
	// The lease becomes the employee's once filled; AGY's stays root's
	// (agyLease): only its app data and tmp are the employee's.
	uid, perm := int(l.Cred.Uid), os.FileMode(0700)
	switch spec.Harness {
	case "claude":
		env, err = claudeLease(d, l, spec.Session, env, servers, time.Now())
	case "codex":
		env, err = codexLease(d, l, env, servers, time.Now())
	case "omp":
		env, args, err = ompLease(ctx, d, l, env, servers, time.Now())
	case "agy":
		env, err = agyLease(ctx, d, l, env, servers, time.Now())
		uid, perm = -1, 0750
	default:
		err = errors.New("employee harness unsupported")
	}
	if err == nil {
		err = d.handOver(uid, int(l.Cred.Gid), perm)
	}
	if err != nil {
		return nil, nil, "", nil, err
	}
	ok = true
	return env, args, d.path, cleanup, nil
}

func mcpCatalog(servers []employeeServer, typ string) map[string]any {
	catalog := map[string]any{}
	for _, s := range servers {
		catalog[s.Name] = map[string]any{"type": typ, "url": s.URL, "headers": map[string]string{"Authorization": "Bearer " + s.Token}}
	}
	return map[string]any{"mcpServers": catalog}
}

var claudeSessionID = regexp.MustCompile(`^[A-Za-z0-9-]{8,64}$`)

// claudeProjectSlug is Claude Code's per-cwd transcript directory name.
func claudeProjectSlug(dir string) string {
	return regexp.MustCompile(`[^A-Za-z0-9]`).ReplaceAllString(dir, "-")
}

func claudeLease(d *leaseDir, l Launch, sess Session, env []string, servers []employeeServer, now time.Time) ([]string, error) {
	var owner struct {
		OAuth struct {
			Access       string   `json:"accessToken"`
			Expires      int64    `json:"expiresAt"`
			Scopes       []string `json:"scopes"`
			Subscription string   `json:"subscriptionType"`
		} `json:"claudeAiOauth"`
	}
	raw, err := os.ReadFile(filepath.Join(ownerHome, ".claude", ".credentials.json"))
	if err != nil || json.Unmarshal(raw, &owner) != nil || owner.OAuth.Access == "" {
		return nil, errors.New("employee Claude: owner model access unavailable")
	}
	if owner.OAuth.Expires < now.Add(employeeLeaseLimit+5*time.Minute).UnixMilli() {
		return nil, errors.New("employee Claude: owner access token needs renewal by the owner Claude runtime")
	}
	// Access only: no refresh token. The real expiry stays, so Claude never
	// tries an early refresh it cannot perform.
	cred := map[string]any{"claudeAiOauth": map[string]any{"accessToken": owner.OAuth.Access, "refreshToken": "", "expiresAt": owner.OAuth.Expires, "scopes": owner.OAuth.Scopes, "subscriptionType": owner.OAuth.Subscription}}
	uid, gid := int(l.Cred.Uid), int(l.Cred.Gid)
	if err = writeEmployeeJSON(d.root, ".credentials.json", cred, l); err != nil {
		return nil, err
	}
	if len(servers) > 0 {
		if err = writeEmployeeJSON(d.root, "mcp.json", mcpCatalog(servers, "http"), l); err != nil {
			return nil, err
		}
	}
	// No CLAUDE.md: settings sources are off, and Start always carries the
	// shared AGENTS.md in the system prompt, once.
	if err = linkEmployee(d.root, SharedRoot+"/skills", "skills", uid, gid); err != nil {
		return nil, err
	}
	// Transcripts outlive the lease: each turn's new cwd points at the
	// session's persistent directory, so --resume finds it.
	if sess.ID != "" {
		if !claudeSessionID.MatchString(sess.ID) {
			return nil, errors.New("employee Claude: invalid session ID")
		}
		store := filepath.Join(l.Home, ".claude", "heimdall-sessions", sess.ID)
		if err = privateMCPDir(store, l); err != nil {
			return nil, errors.New("employee Claude session store unavailable")
		}
		if err = employeeSubdir(d.root, "projects", uid, gid, 0700); err != nil {
			return nil, err
		}
		if err = linkEmployee(d.root, store, filepath.Join("projects", claudeProjectSlug(l.Dir)), uid, gid); err != nil {
			return nil, err
		}
	}
	env = setEnv(env, "CLAUDE_CONFIG_DIR", d.path)
	return setEnv(env, "ENABLE_CLAUDEAI_MCP_SERVERS", "false"), nil
}

// jwtExpiry reads a JWT's exp claim without trusting it for anything else.
func jwtExpiry(token string) (time.Time, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return time.Time{}, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(parts[1])
	var claims struct {
		Exp int64 `json:"exp"`
	}
	if err != nil || json.Unmarshal(raw, &claims) != nil || claims.Exp == 0 {
		return time.Time{}, false
	}
	return time.Unix(claims.Exp, 0), true
}

func codexLease(d *leaseDir, l Launch, env []string, servers []employeeServer, now time.Time) ([]string, error) {
	var owner struct {
		Mode   string `json:"auth_mode"`
		Tokens struct {
			ID      string `json:"id_token"`
			Access  string `json:"access_token"`
			Account string `json:"account_id"`
		} `json:"tokens"`
	}
	raw, err := os.ReadFile(filepath.Join(ownerHome, ".codex", "auth.json"))
	if err != nil || json.Unmarshal(raw, &owner) != nil || owner.Tokens.Access == "" || owner.Tokens.ID == "" {
		return nil, errors.New("employee Codex: owner model access unavailable")
	}
	if exp, ok := jwtExpiry(owner.Tokens.Access); !ok || exp.Before(now.Add(employeeLeaseLimit+5*time.Minute)) {
		return nil, errors.New("employee Codex: owner access token needs renewal by the owner Codex runtime")
	}
	// Access only. A fresh last_refresh keeps Codex from attempting a refresh.
	auth := map[string]any{"OPENAI_API_KEY": nil, "tokens": map[string]any{"id_token": owner.Tokens.ID, "access_token": owner.Tokens.Access, "refresh_token": "", "account_id": owner.Tokens.Account}, "last_refresh": now.UTC().Format(time.RFC3339)}
	if owner.Mode != "" {
		auth["auth_mode"] = owner.Mode
	}
	uid, gid := int(l.Cred.Uid), int(l.Cred.Gid)
	if err = writeEmployeeJSON(d.root, "auth.json", auth, l); err != nil {
		return nil, err
	}
	if err = linkEmployee(d.root, SharedRoot+"/AGENTS.md", "AGENTS.md", uid, gid); err != nil {
		return nil, err
	}
	// Rollouts outlive the lease so thread/resume finds them.
	sessions := filepath.Join(l.Home, ".codex", "sessions")
	if err = privateMCPDir(sessions, l); err != nil {
		return nil, errors.New("employee Codex session store unavailable")
	}
	if err = linkEmployee(d.root, sessions, "sessions", uid, gid); err != nil {
		return nil, err
	}
	env = setEnv(env, "CODEX_HOME", d.path)
	for _, s := range servers {
		env = setEnv(env, codexTokenEnv(s.Name), s.Token)
	}
	return env, nil
}

// employeeLeaseParents hold every employee lease (access-only logins and MCP
// tokens), relative to the employee home.
var employeeLeaseParents = []string{".heimdall/turn-agents", ".pi/turn-agents"}

// employeeHomeDenied are employee-home paths no employee reader may open:
// native configs and every caller's native transcripts. The lease parents
// are not listed: leases link the shared skills and instructions, and Claude
// matches deny rules on the path the model names (a lease link), not the
// resolved /opt/assistant path (checked on 2.1.332). Claude denies the lease
// secrets by name (employeeLeaseSecrets); OMP resolves links, so it
// restricts the whole lease parents (ompEmployeeSettings, checked on 19.2.1).
var employeeHomeDenied = []string{".pi", ".codex", ".claude", ".gemini", ".omp", ".local/state/heimdall/sessions"}

// employeeLeaseSecrets are the files a lease holds at its top level
// (access-only logins, MCP tokens, native config) and its transcript links,
// as Claude Read globs relative to one lease directory.
// antigravity-cli/** is an AGY lease's app data: its access-only login
// (antigravity-oauth-token), jetbox_summaries_proto.pb and conversations/*.db,
// which keep each session's mcpServers headers (the caller's bearer).
var employeeLeaseSecrets = []string{"*.json", "*.db*", "*.yml", "*.toml", "projects/**", "sessions/**", "antigravity-cli/**"}

// ompEmployeeSettings is the lease's OMP config.yml (JSON is valid YAML).
// OMP 19.2.1 runs on when an --extension fails to load, so the guard alone
// is not enough: tools.restrictedFolders asks for approval on any read there
// in every approval mode (--auto-approve included), and an approval request
// ends an employee turn as needs human. dev.autoqa off removes report_issue,
// which posts to OMP's own service.
func ompEmployeeSettings(home string) map[string]any {
	restricted := []string{ownerHome}
	if ownerHome != "/root" {
		restricted = append(restricted, "/root")
	}
	for _, d := range append(slices.Clone(employeeHomeDenied), employeeLeaseParents...) {
		restricted = append(restricted, filepath.Join(home, d))
	}
	restricted = append(restricted, brokerLeaseRoot)
	return map[string]any{
		"disabledProviders": []string{"claude", "claude-plugins", "codex", "cursor", "gemini", "opencode", "mcp-json", "vscode", "windsurf"},
		"mcp":               map[string]any{"enableProjectConfig": false},
		"dev":               map[string]any{"autoqa": false},
		"tools":             map[string]any{"restrictedFolders": restricted},
	}
}

func ompLease(ctx context.Context, d *leaseDir, l Launch, env []string, servers []employeeServer, now time.Time) ([]string, []string, error) {
	auth, settings, err := employeePiSnapshot(filepath.Join(ownerHome, ".pi", "agent"), now)
	if err != nil {
		return nil, nil, errors.New(strings.Replace(err.Error(), "employee Pi", "employee OMP", 1))
	}
	// MCP comes only from this lease's mcp.json: no project .mcp.json or
	// .omp/mcp.json and no other tool's config (checked on OMP 19.2.1).
	cfg := ompEmployeeSettings(l.Home)
	if err = writeEmployeeJSON(d.root, "config.yml", cfg, l); err != nil {
		return nil, nil, err
	}
	data, _ := json.Marshal(map[string]any{"access": auth.Access, "refresh": "", "expires": auth.Expires, "accountId": auth.AccountID})
	db, err := ompSeededDB(ctx, l, env, cfg, string(data))
	if err != nil {
		return nil, nil, err
	}
	uid, gid := int(l.Cred.Uid), int(l.Cred.Gid)
	if err = writeEmployeeFile(d.root, "agent.db", db, uid, gid, 0600); err != nil {
		return nil, nil, err
	}
	if len(servers) > 0 {
		if err = writeEmployeeJSON(d.root, "mcp.json", mcpCatalog(servers, "http"), l); err != nil {
			return nil, nil, err
		}
	}
	for name, target := range map[string]string{"AGENTS.md": SharedRoot + "/AGENTS.md", "skills": SharedRoot + "/skills"} {
		if err = linkEmployee(d.root, target, name, uid, gid); err != nil {
			return nil, nil, err
		}
	}
	env = setEnv(env, "PI_CODING_AGENT_DIR", d.path)
	var args []string
	if m, _ := settings["defaultModel"].(string); m != "" {
		args = append(args, "--model", "openai-codex/"+m)
	}
	return env, args, nil
}

// ompDBLimit bounds the agent.db an OMP initialisation may hand back.
const ompDBLimit = 64 << 20

// ompSeededDB is OMP's own agent.db with the access-only lease credential
// inserted. OMP makes its schema itself (`omp config list`, as the employee
// uid), in a separate employee-owned directory, so the lease stays root's
// until it is filled. Root copies the database out through a pinned
// handle (a regular file the employee uid owns, one link), inserts in a
// root-private scratch copy (never by a pathname under the employee home,
// so no planted symlink, journal or WAL there is followed), and returns it.
func ompSeededDB(ctx context.Context, l Launch, env []string, cfg map[string]any, credential string) ([]byte, error) {
	failed := errors.New("employee OMP: agent directory initialisation failed")
	seed, err := newLeaseDir(l, employeeLeaseParents[0], "omp-init-")
	if err != nil {
		return nil, failed
	}
	defer seed.remove()
	defer seed.close()
	if err = writeEmployeeJSON(seed.root, "config.yml", cfg, l); err != nil {
		return nil, failed
	}
	if err = seed.handOver(int(l.Cred.Uid), int(l.Cred.Gid), 0700); err != nil {
		return nil, failed
	}
	initCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(initCtx, l.Path, "config", "list")
	cmd.Dir, cmd.Env = l.Dir, setEnv(slices.Clone(env), "PI_CODING_AGENT_DIR", seed.path)
	setProcAttr(cmd, l.Cred)
	if cmd.Run() != nil {
		return nil, failed
	}
	bad := errors.New("employee OMP: agent database is unsafe")
	db, err := readEmployeeFile(seed.root, "agent.db", l.Cred.Uid, ompDBLimit)
	if err != nil {
		return nil, bad
	}
	wal, err := readEmployeeFile(seed.root, "agent.db-wal", l.Cred.Uid, ompDBLimit)
	if errors.Is(err, fs.ErrNotExist) {
		wal, err = nil, nil
	}
	if err != nil {
		return nil, bad
	}
	scratch, err := os.MkdirTemp("", "heimdall-omp-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(scratch)
	path := filepath.Join(scratch, "agent.db")
	if err = os.WriteFile(path, db, 0600); err != nil {
		return nil, err
	}
	if wal != nil {
		if err = os.WriteFile(path+"-wal", wal, 0600); err != nil {
			return nil, err
		}
	}
	written := errors.New("employee OMP: model lease could not be written")
	// trusted_schema off and no triggers: a database the employee uid wrote
	// runs no SQL of its own on root's insert.
	conn, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_pragma=trusted_schema(0)")
	if err != nil {
		return nil, written
	}
	var triggers int
	err = conn.QueryRowContext(ctx, "SELECT count(*) FROM sqlite_master WHERE type = 'trigger'").Scan(&triggers)
	if err == nil && triggers != 0 {
		err = bad
	}
	if err == nil {
		_, err = conn.ExecContext(ctx, "INSERT INTO auth_credentials(provider, credential_type, data) VALUES('openai-codex', 'oauth', ?)", credential)
	}
	if err == nil {
		_, err = conn.ExecContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)")
	}
	if e := conn.Close(); err == nil {
		err = e
	}
	if err != nil {
		return nil, written
	}
	// Everything must be in agent.db itself: the lease gets no WAL.
	if st, err := os.Stat(path + "-wal"); err == nil && st.Size() > 0 {
		return nil, written
	}
	return os.ReadFile(path)
}

// agyAppDir is the --app-data-dir an AGY lease runs with: agy acp reads
// <gemini-dir>/<agyAppDir>/settings.json and its login there, and
// <gemini-dir>/config/hooks.json (checked with strace on 1.5.27).
const agyAppDir = "antigravity-cli"

// agyTokenFile is the owner's AGY login (1 h access token, token.expiry
// RFC3339Nano). Heimdall only reads it: agy renews it itself.
func agyTokenFile() string {
	return filepath.Join(ownerHome, ".gemini", agyAppDir, "antigravity-oauth-token")
}

// agyRenewal is the access part of the last renewed owner login, for the
// owner refresh token it came from (by hash), so turns in the same hour
// share one renewal. Never the refresh token itself.
type agyRenewal struct {
	access, tokenType, expiry string
	source                    [sha256.Size]byte
}

// agyRenewMu serializes renewals and owner write-backs across turns (and
// agyRenewLock across Heimdall processes).
var (
	agyRenewMu sync.Mutex
	agyRenewed *agyRenewal
)

// agyTrustedPath is root's system PATH. The renewal runs as root with the
// owner's refresh token, so its agy is found here, never on the employee's
// run-as PATH (which starts in the employee's own home).
const agyTrustedPath = "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// agyRenewBinary resolves the agy the renewal runs. A variable for tests.
var agyRenewBinary = func() (string, error) { return trustedExecutable("agy", agyTrustedPath) }

// trustedExecutable finds name on path and returns its real path only if
// the file and every directory above both the found link and its target
// are root-owned and neither group- nor world-writable.
func trustedExecutable(name, path string) (string, error) {
	for _, dir := range filepath.SplitList(path) {
		if dir == "" || !filepath.IsAbs(dir) {
			continue
		}
		found := filepath.Join(dir, name)
		if _, err := os.Lstat(found); err != nil {
			continue
		}
		real, err := filepath.EvalSymlinks(found)
		if err != nil {
			return "", fmt.Errorf("%s: unresolvable", found)
		}
		st, err := os.Stat(real)
		if err != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0o111 == 0 {
			return "", fmt.Errorf("%s: not an executable file", real)
		}
		for _, p := range append(ancestors(real), ancestors(dir)...) {
			if err := rootOnly(p); err != nil {
				return "", err
			}
		}
		return real, nil
	}
	return "", fmt.Errorf("%s not found on %s", name, path)
}

// ancestors is p and every directory above it, up to /.
func ancestors(p string) []string {
	var out []string
	for p = filepath.Clean(p); ; p = filepath.Dir(p) {
		out = append(out, p)
		if p == "/" || p == "." {
			return out
		}
	}
}

// rootOnly: p (symlinks not followed) is owned by root and not writable by
// group or others.
func rootOnly(p string) error {
	st, err := os.Lstat(p)
	if err != nil {
		return fmt.Errorf("%s: %v", p, err)
	}
	stat, ok := st.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != 0 {
		return fmt.Errorf("%s is not owned by root", p)
	}
	if st.Mode()&os.ModeSymlink == 0 && st.Mode().Perm()&0o022 != 0 {
		return fmt.Errorf("%s is group- or world-writable (mode %04o)", p, st.Mode().Perm())
	}
	return nil
}

// agyRenewEnv is the renewal's environment: only these from root's own,
// then HOME (the scratch) and PATH (agyTrustedPath) set by Heimdall.
var agyRenewEnv = []string{"USER", "TERM", "LANG", "LC_ALL", "TZ", "SSL_CERT_FILE", "SSL_CERT_DIR"}

// agyRenew returns a renewed copy of the owner's login without touching the
// owner's file. agy renews only a login that has expired: `agy usage
// --json` left one with 29 minutes left unchanged (1.5.27, Contabo,
// 2026-12-09). So the copy's expiry is moved into the past in a private
// scratch HOME under the owner's home, root's trusted agy renews it there
// (as root, an allowlisted environment with that HOME, 20 s), and the
// scratch is removed. The caller writes a rotated refresh token back to the
// owner (agyWriteBack). A variable for tests.
var agyRenew = func(ctx context.Context, bin string, owner []byte) ([]byte, error) {
	var login map[string]any
	if json.Unmarshal(owner, &login) != nil {
		return nil, errors.New("owner AGY login unreadable")
	}
	token, _ := login["token"].(map[string]any)
	if token == nil {
		return nil, errors.New("owner AGY login unreadable")
	}
	token["expiry"] = time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)
	raw, err := json.Marshal(login)
	if err != nil {
		return nil, err
	}
	// Renewals run one at a time (agyRenewMu, and agyRenewLock across
	// processes): any scratch here was left by a crash and still holds a
	// refresh token copy.
	parent := filepath.Join(ownerHome, ".gemini")
	if left, _ := filepath.Glob(filepath.Join(parent, "heimdall-renew-*")); len(left) > 0 {
		for _, d := range left {
			if st, err := os.Lstat(d); err == nil && st.IsDir() {
				os.RemoveAll(d)
			}
		}
	}
	scratch, err := os.MkdirTemp(parent, "heimdall-renew-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(scratch)
	dir := filepath.Join(scratch, ".gemini", agyAppDir)
	if err = os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	file := filepath.Join(dir, "antigravity-oauth-token")
	if err = os.WriteFile(file, raw, 0600); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "usage", "--json")
	cmd.Dir = scratch
	// An allowlist, never root's whole environment: Heimdall's secrets
	// (signing key, bot tokens) and anything else stay out.
	env := []string{"HOME=" + scratch, "PATH=" + agyTrustedPath}
	for _, name := range agyRenewEnv {
		if v, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+v)
		}
	}
	cmd.Env = env
	cmd.Stdout, cmd.Stderr = io.Discard, io.Discard
	cmd.WaitDelay = 2 * time.Second
	if err = cmd.Run(); err != nil {
		return nil, errors.New("agy usage did not renew the login")
	}
	return os.ReadFile(file)
}

// agyOwnerLogin is the owner's AGY login, access only, with at least the
// lease's life left: the owner's file when it has, else one renewal
// (shared across turns). Still short after that refuses the launch, as
// Codex's. Under the lock the owner's file and the clock are read again: a
// turn that waited may find another's renewal, or a rotated refresh token
// that turn wrote back, and never renews with a stale one.
func agyOwnerLogin(ctx context.Context, now time.Time) (map[string]any, error) {
	refused := errors.New("employee AGY: owner access token needs renewal by the owner AGY runtime")
	owner, err := os.ReadFile(agyTokenFile())
	if err != nil {
		return nil, refused
	}
	if login, ok := readAgyLogin(owner, now); ok {
		return login, nil
	}
	agyRenewMu.Lock()
	defer agyRenewMu.Unlock()
	unlock, err := agyRenewLock(ctx)
	if err != nil {
		return nil, refused
	}
	defer unlock()
	if n := time.Now(); n.After(now) {
		now = n
	}
	if owner, err = os.ReadFile(agyTokenFile()); err != nil {
		return nil, refused
	}
	if login, ok := readAgyLogin(owner, now); ok {
		return login, nil
	}
	source, ok := agyRefreshSource(owner)
	if !ok {
		return nil, refused
	}
	if c := agyRenewed; c != nil && c.source == source {
		if login, ok := agyCachedLogin(owner, c, now); ok {
			return login, nil // another turn renewed it
		}
	}
	bin, err := agyRenewBinary()
	if err != nil {
		return nil, refused
	}
	renewed, err := agyRenew(ctx, bin, owner)
	if err != nil {
		return nil, refused
	}
	if rotated, ok := agyRefreshSource(renewed); ok && rotated != source {
		// The server rotated the refresh token: the owner's old one may be
		// dead, so the renewed login replaces the owner's file (even one too
		// short for a lease), or the owner's own agy is signed out. Never
		// the copy with the forged expiry: it must hold a live access token.
		if _, live := readAgyLogin(renewed, time.Now().Add(-employeeLeaseLimit-5*time.Minute)); !live {
			return nil, refused
		}
		if err = agyWriteBack(owner, renewed); err != nil {
			// The owner's own agy signed in or renewed meanwhile: its file
			// stands. A login there that outlives the lease is used as is
			// (this renewal is dropped, never cached); else refused.
			if errors.Is(err, errAgyOwnerChanged) {
				if current, e := os.ReadFile(agyTokenFile()); e == nil {
					if login, ok := readAgyLogin(current, now); ok {
						return login, nil
					}
				}
			}
			return nil, refused
		}
		source = rotated // keyed on the new token
	}
	login, ok := readAgyLogin(renewed, now)
	if !ok {
		return nil, refused
	}
	token := login["token"].(map[string]any)
	c := &agyRenewal{source: source}
	c.access, _ = token["access_token"].(string)
	c.tokenType, _ = token["token_type"].(string)
	c.expiry, _ = token["expiry"].(string)
	agyRenewed = c
	return login, nil
}

// errAgyOwnerChanged: the owner's login changed while it was renewed.
var errAgyOwnerChanged = errors.New("owner AGY login changed during the renewal")

// agyRenewLock takes the cross-process renewal lock: an exclusive flock on
// <owner home>/.gemini/.heimdall-agy-renew.lock (0600, never removed), so
// two Heimdall processes never renew or write back at once. agy itself does
// not take it: the owner's own agy can still renew meanwhile, which
// agyWriteBack's compare narrows (never clobbers) but cannot close.
func agyRenewLock(ctx context.Context) (func(), error) {
	path := filepath.Join(ownerHome, ".gemini", ".heimdall-agy-renew.lock")
	fd, err := syscall.Open(path, syscall.O_RDWR|syscall.O_CREAT|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0600)
	if err != nil {
		return nil, err
	}
	f := os.NewFile(uintptr(fd), path)
	deadline := time.Now().Add(30 * time.Second)
	for {
		err = syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { syscall.Flock(fd, syscall.LOCK_UN); f.Close() }, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) || ctx.Err() != nil || time.Now().After(deadline) {
			f.Close()
			return nil, errors.New("owner AGY renewal lock unavailable")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// agyWriteBack replaces the owner's login with renewed (validated by the
// caller: an access token outliving a lease, so never the copy with the
// forged past expiry): a 0600 temp file in the same directory, written,
// synced and closed first; then, only if the owner's file is still what was
// renewed from (read again right before), renamed over it. A changed owner
// file is never clobbered (errAgyOwnerChanged).
func agyWriteBack(owner, renewed []byte) error {
	file := agyTokenFile()
	tmp, err := os.CreateTemp(filepath.Dir(file), ".heimdall-token-")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err = tmp.Chmod(0600); err == nil {
		if _, err = tmp.Write(renewed); err == nil {
			err = tmp.Sync()
		}
	}
	if e := tmp.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	if now, err := os.ReadFile(file); err != nil || !bytes.Equal(now, owner) {
		return errAgyOwnerChanged
	}
	return os.Rename(tmp.Name(), file)
}

// agyCachedLogin is the owner's login with a cached renewal's access fields,
// refresh token removed, if it outlives the lease.
func agyCachedLogin(owner []byte, c *agyRenewal, now time.Time) (map[string]any, bool) {
	var login map[string]any
	if json.Unmarshal(owner, &login) != nil {
		return nil, false
	}
	token, _ := login["token"].(map[string]any)
	if token == nil {
		return nil, false
	}
	token["access_token"], token["expiry"] = c.access, c.expiry
	if c.tokenType != "" {
		token["token_type"] = c.tokenType
	}
	raw, err := json.Marshal(login)
	if err != nil {
		return nil, false
	}
	return readAgyLogin(raw, now)
}

// agyRefreshSource identifies the owner login a renewal came from, so a new
// owner sign-in never reuses another account's renewed token.
func agyRefreshSource(owner []byte) ([sha256.Size]byte, bool) {
	var login struct {
		Token struct {
			Refresh string `json:"refresh_token"`
		} `json:"token"`
	}
	if json.Unmarshal(owner, &login) != nil || login.Token.Refresh == "" {
		return [sha256.Size]byte{}, false
	}
	return sha256.Sum256([]byte(login.Token.Refresh)), true
}

// readAgyLogin returns a login with its refresh token removed, if its
// access token outlives the lease.
func readAgyLogin(raw []byte, now time.Time) (map[string]any, bool) {
	var login map[string]any
	if json.Unmarshal(raw, &login) != nil {
		return nil, false
	}
	token, _ := login["token"].(map[string]any)
	access, _ := token["access_token"].(string)
	expiry, _ := token["expiry"].(string)
	exp, err := time.Parse(time.RFC3339Nano, expiry)
	if access == "" || err != nil || exp.Before(now.Add(employeeLeaseLimit+5*time.Minute)) {
		return nil, false
	}
	// Access only: agy cannot renew it, and runs on until the real expiry.
	token["refresh_token"] = ""
	return login, true
}

// agyEmployeeSettings is the lease's settings.json. agy 1.5.27 honors
// toolPermission (request-review: commands, non-workspace reads and MCP
// calls ask the client, and Heimdall's bridge answers) but was not seen to
// enforce permissions.allow/deny over ACP; the rules are written for a
// version that does, never relied on.
func agyEmployeeSettings(dir string, l Launch, servers []employeeServer) map[string]any {
	app := filepath.Join(dir, agyAppDir)
	deny := []string{"command(*)", "write_file(*)", "read_file(/root)"}
	if ownerHome != "/root" {
		deny = append(deny, "read_file("+ownerHome+")")
	}
	deny = append(deny, "read_file("+filepath.Join(app, "antigravity-oauth-token")+")", "read_file("+filepath.Join(app, "conversations")+")")
	for _, d := range employeeHomeDenied {
		deny = append(deny, "read_file("+filepath.Join(l.Home, d)+")")
	}
	allow := []string{"read_file(" + SharedRoot + ")"}
	if l.Dir != "" {
		allow = append(allow, "read_file("+l.Dir+")")
	}
	if len(servers) > 0 {
		// Only approved servers are passed in session/new (agy.go).
		allow = append(allow, "mcp(mellanni/*)")
	} else {
		deny = append(deny, "mcp(*)")
	}
	return map[string]any{"toolPermission": "request-review", "allowNonWorkspaceAccess": false, "permissions": map[string]any{"allow": allow, "deny": deny}}
}

// agyEmployeeAgent is the restricted agent employee AGY runs as (--agent).
const agyEmployeeAgent = "heimdall-employee"

// agyEmployeeAgentMD is its config/agents/<name>/agent.md. On agy 1.5.27,
// with no hooks at all, an agent declared so exposes only read_file,
// search_web and agy's own MCP and task tools (call_mcp_tool,
// list_resources, read_resource, manage_task): run_command, write_file,
// edit_file and every subagent, swarm, workflow and schedule tool do not
// exist (checked on Contabo 2026-12-09). It is the fail-closed tool
// allowlist, as employee Claude's --tools.
const agyEmployeeAgentMD = `---
name: heimdall-employee
description: Restricted read-only employee assistant
mainAgent: true
subagent: false
commandExecutionPolicy: off
tools:
  - read_file
  - search_web
---
`

// agyLease makes employee AGY's --gemini-dir: the owner's access-only login,
// settings, the restricted agent, the PreToolUse guard and the shared
// skills. MCP servers are never written here: they go in-band in
// session/new (agy.go). agy keeps each session's mcpServers headers (the
// caller's bearer) in conversations/<id>.db, so that store stays inside
// this lease and goes with it when the turn ends: employees share one uid,
// and no bearer outlives its turn on disk. Employee AGY turns therefore
// never resume (Start).
//
// The controls are immutable to every employee process: the lease itself,
// config/ (hooks.json, the agent) and settings.json stay root's,
// group-readable (root:<employee gid>, 0750 directories, 0640 files).
// Only the app data (antigravity-cli: login, caches, conversations) and
// tmp (TMPDIR) are the employee's. agy 1.5.27 reads settings.json only
// from antigravity-cli (strace, Contabo 2026-12-09), so that file sits in
// an employee-owned directory: the employee uid cannot change it, but
// could replace it; the Landlock sandbox (agy_sandbox_linux.go) and the
// restricted agent (no write tools) stand behind that. agy's own writes to
// config/ (config.json, mcp_config.json, .migrated) fail and it runs on.
func agyLease(ctx context.Context, d *leaseDir, l Launch, env []string, servers []employeeServer, now time.Time) ([]string, error) {
	login, err := agyOwnerLogin(ctx, now)
	if err != nil {
		return nil, err
	}
	uid, gid := int(l.Cred.Uid), int(l.Cred.Gid)
	agent := filepath.Join("config", "agents", agyEmployeeAgent)
	for _, sub := range []struct {
		name string
		uid  int
		perm os.FileMode
	}{
		{agyAppDir, uid, 0700},
		{filepath.Join(agyAppDir, "conversations"), uid, 0700},
		{"tmp", uid, 0700},
		{"config", -1, 0750},
		{filepath.Join("config", "agents"), -1, 0750},
		{agent, -1, 0750},
	} {
		if err = employeeSubdir(d.root, sub.name, sub.uid, gid, sub.perm); err != nil {
			return nil, err
		}
	}
	if err = writeEmployeeJSON(d.root, filepath.Join(agyAppDir, "antigravity-oauth-token"), login, l); err != nil {
		return nil, err
	}
	settings, err := json.Marshal(agyEmployeeSettings(d.path, l, servers))
	if err != nil {
		return nil, err
	}
	if err = writeEmployeeFile(d.root, filepath.Join(agyAppDir, "settings.json"), settings, -1, gid, 0640); err != nil {
		return nil, err
	}
	executable, err := employeeHookBinary()
	if err != nil {
		return nil, err
	}
	command := "'" + strings.ReplaceAll(executable, "'", "'\\''") + "' hook agy-employee-guard"
	hooks, err := json.Marshal(map[string]any{"hooks": map[string]any{"PreToolUse": []any{map[string]any{"matcher": ".*", "hooks": []any{map[string]any{"type": "command", "command": command, "timeout": 5}}}}}})
	if err != nil {
		return nil, err
	}
	if err = writeEmployeeFile(d.root, filepath.Join("config", "hooks.json"), hooks, -1, gid, 0640); err != nil {
		return nil, err
	}
	if err = writeEmployeeFile(d.root, filepath.Join(agent, "agent.md"), []byte(agyEmployeeAgentMD), -1, gid, 0640); err != nil {
		return nil, err
	}
	if err = linkEmployee(d.root, SharedRoot+"/skills", filepath.Join("config", "skills"), -1, gid); err != nil {
		return nil, err
	}
	// Read by the guard (the lease whose cached MCP schemas it may admit)
	// and the sandbox (agy_sandbox_linux.go). agy's temporary files stay in
	// the lease.
	env = setEnv(env, "HEIMDALL_AGY_LEASE", d.path)
	return setEnv(env, "TMPDIR", filepath.Join(d.path, "tmp")), nil
}

// employeeRuntimePreflight fails a turn whose engine the employee uid could
// not load, naming the path and the fix, instead of a native crash such as
// "Cannot find module 'jiti'". It never changes permissions itself.
func employeeRuntimePreflight(engine, path string) error {
	paths := []string{path}
	if engine == "pi" {
		paths = append(paths, SharedRoot+"/runtime/node", SharedRoot+"/runtime/pi", SharedRoot+"/runtime/pi/dist", SharedRoot+"/runtime/pi/node_modules")
	}
	if engine == "agy" {
		// agy runs a PreToolUse hook it cannot start as allowed: the guard
		// binary must be runnable by the employee account.
		guard, err := employeeHookBinary()
		if err != nil {
			return err
		}
		paths = append(paths, guard)
	}
	for _, p := range paths {
		if err := worldReadable(p); err != nil {
			return fmt.Errorf("employee %s runtime %s is not readable by the employee account (%v); as root rerun deploy/contabo/employee-layout.sh install after every harness upgrade", engine, p, err)
		}
	}
	return nil
}

// worldReadable: every ancestor searchable by others, the target readable
// (and searchable/executable) by others, after resolving symlinks.
func worldReadable(path string) error {
	real, err := filepath.EvalSymlinks(path)
	if err != nil {
		return errors.New("missing")
	}
	current := "/"
	for _, part := range strings.Split(strings.TrimPrefix(filepath.Dir(real), "/"), "/") {
		if part == "" {
			continue
		}
		current = filepath.Join(current, part)
		st, err := os.Stat(current)
		if err != nil || st.Mode().Perm()&0001 == 0 {
			return fmt.Errorf("%s is not world-searchable", current)
		}
	}
	st, err := os.Stat(real)
	if err != nil {
		return errors.New("missing")
	}
	need := os.FileMode(0004)
	if st.IsDir() || st.Mode().Perm()&0100 != 0 {
		need |= 0001
	}
	if st.Mode().Perm()&need != need {
		return fmt.Errorf("mode %04o", st.Mode().Perm())
	}
	return nil
}

func ownedOnce(st os.FileInfo, uid uint32) bool {
	stat, ok := st.Sys().(*syscall.Stat_t)
	return ok && stat.Uid == uid && stat.Nlink == 1
}

// employeeLeaseStale: older than any leased process can live (25 min limit),
// so another instance's running lease is never touched.
const employeeLeaseStale = employeeLeaseLimit + 5*time.Minute

// SweepEmployeeLeases removes lease directories a crash left behind under the
// employee home (~/.heimdall/turn-agents, ~/.pi/turn-agents). Root only, at
// startup. Removal goes through os.Root on the employee home, so a planted
// symlink can never lead outside it. It returns how many were removed.
func (a Accounts) SweepEmployeeLeases(now time.Time) (int, error) {
	if os.Getuid() != 0 {
		return 0, nil
	}
	r, acct, err := a.account(core.RoleEmployee)
	if err != nil {
		return 0, nil // no employee account configured
	}
	_, owner, err := a.account(core.RoleOwner)
	if err != nil {
		return 0, err
	}
	if err = checkEmployee(r.User, acct, owner); err != nil {
		return 0, err
	}
	return sweepLeases(acct.u.HomeDir, now)
}

func sweepLeases(home string, now time.Time) (int, error) {
	if home == "" || home == "/" || home == "/root" || home == ownerHome {
		return 0, errors.New("employee home unsafe for lease sweep")
	}
	root, err := os.OpenRoot(home)
	if err != nil {
		return 0, nil // no employee home yet
	}
	defer root.Close()
	removed := 0
	var failed error
	for _, parent := range employeeLeaseParents {
		st, err := root.Lstat(parent)
		if err != nil || !st.IsDir() {
			continue // absent, or a planted symlink: never followed
		}
		dir, err := root.Open(parent)
		if err != nil {
			continue
		}
		entries, err := dir.ReadDir(-1)
		dir.Close()
		if err != nil {
			continue
		}
		for _, e := range entries {
			name := parent + "/" + e.Name()
			info, err := root.Lstat(name)
			if err != nil || !info.ModTime().Before(now.Add(-employeeLeaseStale)) {
				continue
			}
			if err = root.RemoveAll(name); err != nil {
				failed = errors.New("employee lease sweep incomplete")
				continue
			}
			removed++
		}
	}
	return removed, failed
}
