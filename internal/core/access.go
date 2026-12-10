package core

// Pi access-control.ts semantics. Files are read by Heimdall, never the child UID.
import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

type accessList struct {
	Users []string `json:"users"`
	Chats []string `json:"chats"`
}
type accessFiles struct {
	White, Black accessList
	Admins       accessList
	Identities   struct {
		Principals map[string]struct {
			Aliases []string `json:"aliases"`
		} `json:"principals"`
	}
	Caps map[string][]string
}

func normID(s string) string {
	s = strings.TrimSpace(s)
	if strings.Contains(s, "@") {
		s = strings.ToLower(s)
	}
	return s
}
func variants(platform, id string) []string {
	id = normID(id)
	if id == "" {
		return nil
	}
	raw := id
	prefixes := []string{platform + "_user_", platform + "_chat_", platform + "_"}
	if platform == "sl" {
		prefixes = []string{"sl_user_", "sl_channel_", "sl_chat_", "sl_"}
	}
	for _, p := range prefixes {
		raw = strings.TrimPrefix(raw, p)
	}
	out := []string{id, raw, platform + "_" + raw, platform + "_user_" + raw, platform + "_chat_" + raw}
	if platform == "sl" {
		out = append(out, "sl_channel_"+raw)
	}
	return out
}
func overlap(a, b []string) bool {
	for _, v := range a {
		if slices.Contains(b, normID(v)) {
			return true
		}
	}
	return false
}
func (f accessFiles) ids(platform, id string) []string {
	out := variants(platform, id)
	// Sort for reproducible alias-chain expansion; normal files have disjoint principals.
	keys := make([]string, 0, len(f.Identities.Principals))
	for k := range f.Identities.Principals {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, p := range keys {
		e := f.Identities.Principals[p]
		var expanded []string
		for _, alias := range append([]string{p}, e.Aliases...) {
			expanded = append(expanded, variants("tg", alias)...)
			expanded = append(expanded, variants("sl", alias)...)
		}
		if overlap(out, expanded) {
			out = append(out, expanded...)
		}
	}
	return out
}

// person is every alias of p: its identity's and, on Slack, its verified
// member ID's.
func (f accessFiles) person(p Principal) []string {
	ids := f.ids(platformID(p), p.ID)
	if p.Platform == PlatformSlack && p.SlackUserID != "" {
		ids = append(ids, f.ids(platformID(p), p.SlackUserID)...)
	}
	return ids
}

func (a Access) files() (accessFiles, bool) {
	var f accessFiles
	for name, dst := range map[string]any{"whitelist.json": &f.White, "blacklist.json": &f.Black, "admins.json": &f.Admins, "identities.json": &f.Identities, "capabilities.json": &f.Caps} {
		raw, e := os.ReadFile(filepath.Join(a.Dir, name))
		if e == nil {
			e = json.Unmarshal(raw, dst)
		}
		if e != nil {
			log.Printf("access: cannot load %s; nobody admitted until it reads again", name)
			return f, false
		}
	}
	return f, true
}
func platformID(p Principal) string {
	if p.Platform == PlatformTelegram {
		return "tg"
	}
	if p.Platform == PlatformSlack {
		return "sl"
	}
	return ""
}

// ErrAccessUnavailable reports that the access files could not be read or
// parsed (for example mid-rewrite). Nobody is admitted meanwhile, the owner
// included; a caller may retry the same message once they read again.
var ErrAccessUnavailable = errors.New("access files unavailable")

// Decide includes conversation admission and capabilities in one root-side snapshot.
// It fails closed: unavailable access files admit nobody.
func (a Access) Decide(p Principal, conv ConvKey) (Role, []string, bool) {
	r, caps, ok, _ := a.Check(p, conv)
	return r, caps, ok
}

// Check is Decide that tells unavailable access files (ErrAccessUnavailable,
// not admitted) apart from a denial (nil error, not admitted).
func (a Access) Check(p Principal, conv ConvKey) (Role, []string, bool, error) {
	return a.check(p, conv, false)
}

// CheckConversationWork admits a verified member to the configured work path.
// A rule replaces the ordinary whitelist for this path only; denials still apply.
func (a Access) CheckConversationWork(p Principal, conv ConvKey) (bool, error) {
	_, _, ok, err := a.check(p, conv, true)
	return ok, err
}

func (a Access) check(p Principal, conv ConvKey, conversationWork bool) (Role, []string, bool, error) {
	if _, ok := (Access{}).Role(p); !ok {
		return "", nil, false, nil
	}
	if a.Dir == "" {
		r, ok := a.Role(p)
		return r, nil, ok, nil
	}
	platform := platformID(p)
	if platform == "" {
		return "", nil, false, nil
	}
	f, ok := a.files()
	if !ok {
		return "", nil, false, ErrAccessUnavailable
	}
	ids := f.person(p)
	chats := f.ids(platform, conv.Chat)
	has := func(list []string, ids []string) bool {
		for _, v := range list {
			if slices.Contains(ids, normID(v)) {
				return true
			}
		}
		return false
	}
	admins := strings.Split(os.Getenv("ADMIN_USER_IDS"), ",")
	for _, admin := range admins {
		if overlap(ids, variants(platform, admin)) {
			return RoleOwner, nil, true, nil
		}
	}
	fileAdmin := has(f.Admins.Users, ids)
	if !fileAdmin && (has(f.Black.Users, ids) || has(f.Black.Chats, chats)) {
		return "", nil, false, nil
	}
	if !conversationWork && !fileAdmin && !has(f.White.Users, ids) && !has(f.White.Chats, chats) {
		return "", nil, false, nil
	}
	var caps []string
	for _, id := range ids {
		for _, cap := range f.Caps[id] {
			if !slices.Contains(caps, cap) {
				caps = append(caps, cap)
			}
		}
	}
	slices.Sort(caps)
	return RoleEmployee, caps, true, nil
}
func (a Access) Capabilities(p Principal, conv ConvKey) []string {
	_, caps, _ := a.Decide(p, conv)
	return caps
}

// OwnerKeys derives notice destinations from the same authority, never config owners on hub.
func (a Access) OwnerKeys() []string {
	if a.Dir == "" {
		keys := make([]string, 0, len(a.Owners))
		for k, v := range a.Owners {
			if v {
				keys = append(keys, k)
			}
		}
		slices.Sort(keys)
		return keys
	}
	f, ok := a.files()
	if !ok {
		return nil
	}
	candidates := strings.Split(os.Getenv("ADMIN_USER_IDS"), ",")
	for p, e := range f.Identities.Principals {
		candidates = append(candidates, p)
		candidates = append(candidates, e.Aliases...)
	}
	var keys []string
	for _, id := range candidates {
		id = normID(id)
		for _, prefix := range []string{"tg_user_", "tg_", "sl_user_", "sl_"} {
			id = strings.TrimPrefix(id, prefix)
		}
		var p Principal
		if numeric(id) {
			p = Principal{Platform: PlatformTelegram, ID: id}
		} else if strings.Contains(id, "@") {
			p = SlackPrincipal(id, "notice-destination", "")
		} else {
			continue
		}
		if r, admitted := a.Role(p); admitted && r == RoleOwner && !slices.Contains(keys, p.Key()) {
			keys = append(keys, p.Key())
		}
	}
	slices.Sort(keys)
	return keys
}

// OwnerIdentities are those of bound (principals as verified in their own
// private chats with the bot) that are owners now and the person who: who's
// own account first. A Slack principal carries its member ID, so an owner
// listed only by that ID is found too, and the same email on another account
// is another person: an email bound to more than one account links nobody,
// only their member IDs do. A Slack who without a member ID is nobody. The
// error is ErrAccessUnavailable.
func (a Access) OwnerIdentities(who Principal, bound []Principal) ([]Principal, error) {
	if who.Platform == PlatformSlack && who.SlackUserID == "" {
		return nil, nil
	}
	var f accessFiles
	if a.Dir != "" {
		var ok bool
		if f, ok = a.files(); !ok {
			return nil, ErrAccessUnavailable
		}
	}
	all := append([]Principal{who}, bound...)
	link := func(p Principal) []string {
		if p.Platform == PlatformSlack && slices.ContainsFunc(all, func(q Principal) bool {
			return q.Key() == p.Key() && q.SlackUserID != "" && !q.SameAccount(p)
		}) {
			return f.ids(platformID(p), p.SlackUserID)
		}
		return f.person(p)
	}
	var ids []string
	if platformID(who) != "" {
		ids = link(who)
	}
	var own, others []Principal
	for _, p := range bound {
		same := p.SameAccount(who)
		if !same && (p.Key() == who.Key() || a.Dir == "" || platformID(p) == "" || !overlap(ids, link(p))) {
			continue // another person, or another account with their email
		}
		role, _, ok, err := a.Check(p, ConvKey{})
		switch {
		case err != nil:
			return nil, err
		case !ok || role != RoleOwner:
		case same:
			own = append(own, p)
		default:
			others = append(others, p)
		}
	}
	return append(own, others...), nil
}

// SamePerson reports whether two verified principals are the same person: the
// same key, or principals linked by the access snapshot's identity aliases (the
// expansion Decide already uses). Without access files only equal keys match.
func (a Access) SamePerson(x, y Principal) bool {
	if x.Key() == y.Key() {
		return true
	}
	px, py := platformID(x), platformID(y)
	if a.Dir == "" || px == "" || py == "" {
		return false
	}
	f, ok := a.files()
	if !ok {
		return false
	}
	return overlap(f.ids(px, x.ID), f.ids(py, y.ID))
}

// ValidateAuthority checks startup authority without reading credentials or requiring
// the staged Pi access files to exist. The files themselves fail closed per turn.
func (a Access) ValidateAuthority() ([]string, error) {
	if a.Dir == "" {
		return nil, nil
	}
	valid := false
	for _, id := range strings.Split(os.Getenv("ADMIN_USER_IDS"), ",") {
		id = normID(id)
		for _, prefix := range []string{"tg_user_", "tg_", "sl_user_", "sl_"} {
			id = strings.TrimPrefix(id, prefix)
		}
		if numeric(id) || strings.Contains(id, "@") || (strings.HasPrefix(id, "U") || strings.HasPrefix(id, "W")) && len(id) > 1 {
			valid = true
		}
	}
	if !valid {
		return nil, fmt.Errorf("Pi access requires non-empty ADMIN_USER_IDS with a verified owner identity; non-hub installs may explicitly set standalone_access and owners")
	}
	var admins accessList
	raw, err := os.ReadFile(filepath.Join(a.Dir, "admins.json"))
	if err == nil && json.Unmarshal(raw, &admins) == nil && (len(admins.Users) > 0 || len(admins.Chats) > 0) {
		return []string{"admins.json is non-empty: entries grant admission only, never owner authority"}, nil
	}
	return nil, nil
}
