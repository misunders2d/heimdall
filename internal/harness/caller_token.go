package harness

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"os"
	"regexp"
	"time"

	"github.com/misunders2d/heimdall/internal/core"
)

const (
	callerTokenKeyEnv = "HEIMDALL_CALLER_TOKEN_KEY"
	mellanniMCPURL    = "https://mcp.bezosapp.uk/mcp"
	callerTokenMargin = time.Minute
)

var slackCallerID = regexp.MustCompile(`^[UW][A-Z0-9]+$`)

// employeeMCPAccess is called once when starting each restricted process.
// Its caller comes from Slack ingress or the scheduler's live creator check.
func employeeMCPAccess(spec Spec, now time.Time) []employeeServer {
	p := spec.Caller.Principal
	if spec.Caller.Role != core.RoleEmployee || p.Platform != core.PlatformSlack ||
		p.Team == "" || p.Email == "" || p.ID != core.NormalizeEmail(p.Email) || !slackCallerID.MatchString(p.SlackUserID) {
		return nil
	}
	key := os.Getenv(callerTokenKeyEnv)
	if len(key) < 32 {
		if spec.Log != nil {
			spec.Log("employee Mellanni MCP unavailable: caller signing key missing or too short")
		}
		return nil
	}
	limit := employeeRunLimit(spec.Timeout)
	claims, _ := json.Marshal(struct {
		Audience string `json:"aud"`
		CallerID string `json:"sub"`
		Email    string `json:"email"`
		IssuedAt int64  `json:"iat"`
		Expiry   int64  `json:"exp"`
		Nonce    string `json:"jti"`
	}{"mellanni-mcp", p.SlackUserID, p.ID, now.Unix(), now.Add(limit + callerTokenMargin).Unix(), rand.Text()})
	b64 := base64.RawURLEncoding
	body := "hw1." + b64.EncodeToString(claims)
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte(body))
	return []employeeServer{{Name: "mellanni", URL: mellanniMCPURL, Token: body + "." + b64.EncodeToString(mac.Sum(nil))}}
}

func employeeRunLimit(limit time.Duration) time.Duration {
	if limit <= 0 {
		return defaultRunTimeout
	}
	return min(limit, employeeLeaseLimit)
}
