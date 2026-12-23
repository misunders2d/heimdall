package config

import (
	"os/user"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/misunders2d/heimdall/internal/core"
)

// OS accounts the tests' configs name, by uid.
var uids = map[string]int{"root": 0, "toor": 0, "boss": 1000, "boss2": 1000, "worker": 1001}

func init() {
	lookupUser = func(name string) (*user.User, error) {
		uid, ok := uids[name]
		if !ok {
			return nil, user.UnknownUserError(name)
		}
		id := strconv.Itoa(uid)
		return &user.User{Uid: id, Gid: id, Username: name, HomeDir: "/home/" + name}, nil
	}
}

func TestParseDefaultsAndAccess(t *testing.T) {
	c, err := Parse([]byte(`{"data_dir":"/tmp/h","mode":"personal","owners":["telegram:1","slack:Owner@Example.com"],
"run_as":{"owner":{"user":"root"},"employee":{"user":"worker"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(c.HarnessOrder, ",") != "codex,claude,pi" || c.MaxParallel != 4 {
		t.Fatalf("defaults: %+v", c)
	}
	c.StandaloneAccess = true
	a := c.Access()
	if r, ok := a.Role(core.Principal{Platform: "telegram", ID: "1", Name: "anything"}); !ok || r != core.RoleOwner {
		t.Fatal("owner not recognised by Telegram user ID")
	}
	if r, ok := a.Role(core.SlackPrincipal("owner@example.com", "T0WORK", "")); !ok || r != core.RoleOwner {
		t.Fatal("owner not recognised by verified Slack email")
	}
	if r, ok := a.Role(core.Principal{Platform: "telegram", ID: "2", Name: "telegram:1"}); !ok || r != core.RoleEmployee {
		t.Fatal("a Telegram caller who is not an owner must be non-root (display name never counts)")
	}
}

func TestParseRejects(t *testing.T) {
	base := `"data_dir":"/tmp/h","mode":"corporate","run_as":{"owner":{"user":"root"},"employee":{"user":"worker"}}`
	for name, doc := range map[string]string{
		"no owners":           `{` + base + `,"standalone_access":true}`,
		"bad principal":       `{` + base + `,"owners":["nocolon"]}`,
		"telegram name":       `{` + base + `,"owners":["telegram:@boss"]}`,
		"slack user ID":       `{` + base + `,"owners":["slack:T1/U2"]}`,
		"owner twice":         `{` + base + `,"owners":["slack:a@b.c","slack:A@B.C"]}`,
		"employee allowlist":  `{` + base + `,"owners":["t:1"],"employees":["t:2"]}`,
		"unknown harness":     `{` + base + `,"owners":["t:1"],"harness_order":["vim"]}`,
		"unknown field":       `{` + base + `,"owners":["t:1"],"token":"x"}`,
		"bad mode":            `{"data_dir":"/tmp/h","mode":"x","owners":["t:1"],"run_as":{"owner":{"user":"root"},"employee":{"user":"worker"}}}`,
		"same OS user":        `{"data_dir":"/tmp/h","mode":"corporate","owners":["t:1"],"run_as":{"owner":{"user":"root"},"employee":{"user":"root"}}}`,
		"no employee account": `{"data_dir":"/tmp/h","mode":"corporate","owners":["t:1"],"run_as":{"owner":{"user":"root"}}}`,
		"employee is root":    `{"data_dir":"/tmp/h","mode":"corporate","owners":["t:1"],"run_as":{"owner":{"user":"boss"},"employee":{"user":"toor"}}}`,
		"employee=owner":      `{"data_dir":"/tmp/h","mode":"corporate","owners":["t:1"],"run_as":{"owner":{"user":"boss"},"employee":{"user":"boss2"}}}`,
		"unknown OS user":     `{"data_dir":"/tmp/h","mode":"corporate","owners":["t:1"],"run_as":{"owner":{"user":"root"},"employee":{"user":"nobody-here"}}}`,
		"telegram no bot":     `{` + base + `,"owners":["t:1"],"telegram":{}}`,
		"telegram bad bot":    `{` + base + `,"owners":["t:1"],"telegram":{"bot_username":"my bot"}}`,
		"telegram token":      `{` + base + `,"owners":["t:1"],"telegram":{"bot_username":"a_bot","token":"x"}}`,
		"guard cap tiny":      `{` + base + `,"owners":["t:1"],"prompt_guard":{"log_max_bytes":1}}`,
		"guard cap negative":  `{` + base + `,"owners":["t:1"],"prompt_guard":{"log_max_bytes":-5}}`,
		"guard unknown key":   `{` + base + `,"owners":["t:1"],"prompt_guard":{"block":true}}`,
	} {
		if _, err := Parse([]byte(doc)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestTelegramBlock(t *testing.T) {
	base := `"data_dir":"/tmp/h","mode":"corporate","owners":["telegram:1"],"run_as":{"owner":{"user":"root"},"employee":{"user":"worker"}}`
	c, err := Parse([]byte(`{` + base + `,"telegram":{"bot_username":"@Example_Test_Bot"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if c.Telegram == nil || c.Telegram.BotUsername != "Example_Test_Bot" {
		t.Fatalf("telegram: %+v", c.Telegram)
	}
	if c, err = Parse([]byte(`{` + base + `}`)); err != nil || c.Telegram != nil {
		t.Fatalf("no telegram block: %+v, %v", c, err)
	}
}

// The owner's page exists only when configured, for one Telegram owner, one
// login and one exact origin.
func TestOwnerPageBlock(t *testing.T) {
	base := `{"data_dir":"/tmp/h","mode":"corporate","owners":["telegram:1"],"run_as":{"owner":{"user":"root"},"employee":{"user":"worker"}}`
	tg := `,"telegram":{"bot_username":"heimdall_bot"}`
	page := func(origin, login, owner string) string {
		return `,"owner_page":{"origin":"` + origin + `","login":"` + login + `","owner":"` + owner + `"}}`
	}
	const origin, login = "https://hub.example.ts.net:9443", "boss@example.com"
	if c, err := Parse([]byte(base + tg + `}`)); err != nil || c.OwnerPage != nil {
		t.Fatalf("no block: %+v %v", c, err)
	}
	c, err := Parse([]byte(base + tg + page(origin, login, "telegram:1")))
	if err != nil || *c.OwnerPage != (OwnerPage{origin, login, "telegram:1"}) {
		t.Fatalf("%+v %v", c, err)
	}
	for name, doc := range map[string]string{
		"no telegram":   base + page(origin, login, "telegram:1"),
		"slack owner":   base + tg + page(origin, login, "slack:boss@example.com"),
		"no owner":      base + tg + page(origin, login, ""),
		"plain http":    base + tg + page("http://hub.example.ts.net:9443", login, "telegram:1"),
		"path":          base + tg + page(origin+"/", login, "telegram:1"),
		"upper case":    base + tg + page("https://Hub.example.ts.net:9443", login, "telegram:1"),
		"no origin":     base + tg + page("", login, "telegram:1"),
		"no login":      base + tg + page(origin, "", "telegram:1"),
		"unknown field": base + tg + `,"owner_page":{"origin":"` + origin + `","login":"` + login + `","owner":"telegram:1","open":true}}`,
	} {
		if _, err := Parse([]byte(doc)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestPromptGuardBlock(t *testing.T) {
	base := `"data_dir":"/tmp/h","mode":"corporate","owners":["telegram:1"],"run_as":{"owner":{"user":"root"},"employee":{"user":"worker"}}`
	for doc, want := range map[string]int64{
		`{` + base + `}`:                                        0,
		`{` + base + `,"prompt_guard":{}}`:                      0,
		`{` + base + `,"prompt_guard":{"log_max_bytes":65536}}`: 65536,
	} {
		c, err := Parse([]byte(doc))
		if err != nil {
			t.Fatal(err)
		}
		if got := c.GuardLogMax(); got != want {
			t.Errorf("%s: cap %d, want %d", doc, got, want)
		}
	}
}

func TestSlackAndSharedCommandConfig(t *testing.T) {
	base := `"data_dir":"/tmp/h","mode":"personal","owners":["slack:owner@example.test"],"run_as":{"owner":{"user":"root"},"employee":{"user":"worker"}}`
	for _, tc := range []struct{ commands, want string }{{"", "stop,cancel"}, {`,"commands":{"unmentioned":["all"]}`, "all"}, {`,"commands":{"unmentioned":[]}`, ""}} {
		c, err := Parse([]byte(`{` + base + `,"slack":{"team_id":"Ttest"}` + tc.commands + `}`))
		if err != nil {
			t.Fatal(err)
		}
		if c.Slack.MaxFileBytes != 200_000_000 || strings.Join(c.UnmentionedCommands(), ",") != tc.want {
			t.Fatalf("wrong defaults %+v", c)
		}
	}
	for _, block := range []string{`"slack":{}`, `"slack":{"team_id":"Ttest","token":"private"}`, `"slack":{"team_id":"Ttest","max_file_bytes":-1}`, `"commands":{"unmentioned":["unknown"]}`} {
		if _, err := Parse([]byte(`{` + base + `,` + block + `}`)); err == nil {
			t.Fatalf("accepted %s", block)
		}
	}
}

func TestReviewUnmentionedAndDedupeConfig(t *testing.T) {
	for _, name := range []string{"use", "next"} {
		_, err := Parse([]byte(`{"data_dir":"/tmp/h","mode":"personal","owners":["slack:owner@example.test"],"run_as":{"owner":{"user":"root"},"employee":{"user":"worker"}},"commands":{"unmentioned":["` + name + `"]}}`))
		if err == nil {
			t.Fatalf("accepted unusable %s", name)
		}
	}
	for _, hours := range []int{0, 1, 720, -1, 721} {
		raw := `{"data_dir":"/tmp/h","mode":"personal","owners":["slack:owner@example.test"],"run_as":{"owner":{"user":"root"},"employee":{"user":"worker"}},"slack":{"team_id":"Ttest","event_dedupe_hours":` + strconv.Itoa(hours) + `}}`
		got, err := Parse([]byte(raw))
		if hours < 0 || hours > 720 {
			if err == nil {
				t.Fatal("invalid retention accepted")
			}
		} else {
			if err != nil {
				t.Fatal(err)
			}
			if hours == 0 && got.Slack.EventDedupeHours != 72 {
				t.Fatal("default retention")
			}
		}
	}
}

func TestSlackIngressRetryWindow(t *testing.T) {
	for _, seconds := range []int{-1, 0, 1, 600, 3600, 3601} {
		raw := `{"data_dir":"/tmp/h","mode":"personal","owners":["slack:owner@example.test"],"run_as":{"owner":{"user":"root"},"employee":{"user":"worker"}},"slack":{"team_id":"Ttest","ingress_retry_seconds":` + strconv.Itoa(seconds) + `}}`
		cfg, err := Parse([]byte(raw))
		if seconds < 0 || seconds > 3600 {
			if err == nil {
				t.Fatal("invalid retry window accepted")
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		want := seconds
		if want == 0 {
			want = 600
		}
		if cfg.Slack.IngressRetrySeconds != want {
			t.Fatal("wrong retry window")
		}
	}
}

func TestSlackDispatchConcurrency(t *testing.T) {
	for _, n := range []int{-1, 0, 1, 8, 128, 129} {
		raw := `{"data_dir":"/tmp/h","mode":"personal","owners":["slack:owner@example.test"],"run_as":{"owner":{"user":"root"},"employee":{"user":"worker"}},"slack":{"team_id":"Ttest","dispatch_concurrency":` + strconv.Itoa(n) + `}}`
		cfg, err := Parse([]byte(raw))
		if n < 0 || n > 128 {
			if err == nil {
				t.Fatal("invalid cap accepted")
			}
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		want := n
		if want == 0 {
			want = 8
		}
		if cfg.Slack.DispatchConcurrency != want {
			t.Fatal("wrong dispatch cap")
		}
	}
}

func TestOwnerSlackLoadValidation(t *testing.T) {
	base := `"data_dir":"/tmp/h","mode":"personal","owners":["telegram:1"],"run_as":{"owner":{"user":"root"},"employee":{"user":"worker"}}`
	c, err := Parse([]byte(`{` + base + `,"owner_slack":{}}`))
	if err != nil || c.OwnerSlack == nil || c.OwnerSlack.Enabled || len(c.OwnerSlack.Scopes) != 13 {
		t.Fatal(c, err)
	}
	if _, err := Parse([]byte(`{` + base + `,"owner_slack":{"scopes":["chat:write"]}}`)); err == nil {
		t.Fatal("write scope accepted at load")
	}
}

func TestSchedulerBlock(t *testing.T) {
	base := `"data_dir":"/tmp/h","mode":"corporate","owners":["telegram:1"],"max_parallel":3,"run_as":{"owner":{"user":"root"},"employee":{"user":"worker"}}`
	c, err := Parse([]byte(`{` + base + `,"scheduler":{"enabled":true,"default_tz":"Europe/Kyiv"}}`))
	if err != nil {
		t.Fatal(err)
	}
	if s := c.Scheduler; !s.On() || s.MaxConcurrent != 2 || s.PerCreator != 1 || s.GraceRecurringSeconds != 7200 || s.GraceOneOffSeconds != 86400 || s.PauseAfter != 3 {
		t.Fatalf("defaults %+v", s)
	}
	if c, err = Parse([]byte(`{` + base + `,"scheduler":{"enabled":false}}`)); err != nil || c.Scheduler.On() {
		t.Fatalf("disabled without a zone: %v", err)
	}
	for _, bad := range []string{
		`"scheduler":{"enabled":true}`,
		`"scheduler":{"enabled":true,"default_tz":"Local"}`,
		`"scheduler":{"enabled":true,"default_tz":"Mars/Base"}`,
		`"scheduler":{"enabled":true,"default_tz":"UTC","max_concurrent":3}`,
		`"scheduler":{"enabled":true,"default_tz":"UTC","pause_after":-1}`,
		`"scheduler":{"enabled":true,"default_tz":"UTC","checkers":{}}`,
	} {
		if _, err := Parse([]byte(`{` + base + `,` + bad + `}`)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

// TestSchedulerCheckersDir: one key names the watch checkers directory; it
// must be a clean absolute path. The older checkers map stays refused.
func TestSchedulerCheckersDir(t *testing.T) {
	base := `"data_dir":"/tmp/h","mode":"corporate","owners":["telegram:1"],"max_parallel":3,"run_as":{"owner":{"user":"root"},"employee":{"user":"worker"}}`
	c, err := Parse([]byte(`{` + base + `,"scheduler":{"enabled":true,"default_tz":"UTC","checkers_dir":"/etc/heimdall/checkers"}}`))
	if err != nil || c.Scheduler.CheckersDir != "/etc/heimdall/checkers" {
		t.Fatalf("checkers_dir: %v", err)
	}
	if c, err = Parse([]byte(`{` + base + `,"scheduler":{"enabled":true,"default_tz":"UTC"}}`)); err != nil || c.Scheduler.CheckersDir != "" {
		t.Fatalf("unset checkers_dir: %v", err)
	}
	for _, bad := range []string{
		`"checkers_dir":"checkers"`,
		`"checkers_dir":"/etc/heimdall/../checkers"`,
		`"checkers_dir":"/etc/heimdall/checkers/"`,
		`"checkers":{"x":{"argv":["/bin/true"]}}`,
	} {
		if _, err := Parse([]byte(`{` + base + `,"scheduler":{"enabled":true,"default_tz":"UTC",` + bad + `}}`)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestSchedulerExternalOrigins(t *testing.T) {
	base := `"data_dir":"/tmp/h","mode":"corporate","owners":["telegram:1"],"max_parallel":3,"run_as":{"owner":{"user":"root"},"employee":{"user":"worker"}}`
	wrap := func(external string) string {
		return `{` + base + `,"scheduler":{"enabled":true,"default_tz":"UTC","control":{"owner":"telegram:1","external":` + external + `}}}`
	}
	c, err := Parse([]byte(wrap(`[{"name":"agentnet","socket":"/root/.agentnet/run-origin.sock","user":"root","people":{"person:sergey":{"principal":"slack:Owner@Example.test"}}}]`)))
	if err != nil {
		t.Fatal(err)
	}
	if o := c.Scheduler.Control.External; len(o) != 1 || o[0].People["person:sergey"].Principal != "slack:Owner@Example.test" {
		t.Fatalf("%+v", o)
	}
	for _, bad := range []string{
		`[{"name":"Agent Net","socket":"/s","user":"root","people":{"p":{"principal":"telegram:1"}}}]`,
		`[{"name":"a","socket":"relative.sock","user":"root","people":{"p":{"principal":"telegram:1"}}}]`,
		`[{"name":"a","socket":"/s","people":{"p":{"principal":"telegram:1"}}}]`,
		`[{"name":"a","socket":"/s","user":"root","people":{}}]`,
		`[{"name":"a","socket":"/s","user":"root","people":{"p":{"principal":"agentnet:p"}}}]`,
		`[{"name":"a","socket":"/s","user":"root","people":{"p":{"principal":"telegram:1","role":"owner"}}}]`,
		`[{"name":"a","socket":"/s","user":"root","people":{"p":{"principal":"telegram:1","source":{"interface":"slack","chat":"D1"}}}}]`,
		`[{"name":"a","socket":"/s","user":"root","people":{"p":{"principal":"telegram:1"}}},{"name":"a","socket":"/t","user":"root","people":{"p":{"principal":"telegram:1"}}}]`,
	} {
		if _, err := Parse([]byte(wrap(bad))); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestRetentionDays(t *testing.T) {
	base := `"data_dir":"/tmp/h","mode":"corporate","owners":["telegram:1"],"run_as":{"owner":{"user":"root"},"employee":{"user":"worker"}}`
	for doc, want := range map[string]time.Duration{
		`{` + base + `}`:                    30 * 24 * time.Hour,
		`{` + base + `,"retention_days":0}`: 0,
		`{` + base + `,"retention_days":7}`: 7 * 24 * time.Hour,
	} {
		c, err := Parse([]byte(doc))
		if err != nil {
			t.Fatal(doc, err)
		}
		if got := c.Retention(); got != want {
			t.Fatalf("%s: retention %v, want %v", doc, got, want)
		}
	}
	if _, err := Parse([]byte(`{` + base + `,"retention_days":-1}`)); err == nil {
		t.Fatal("negative retention_days accepted")
	}
}
