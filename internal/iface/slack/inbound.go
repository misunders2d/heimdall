package slack

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/misunders2d/heimdall/internal/core"
	"github.com/misunders2d/heimdall/internal/router"
	"github.com/misunders2d/heimdall/internal/store"
)

type eventMessage struct {
	ingressControl bool
	Type           string      `json:"type"`
	Subtype        string      `json:"subtype"`
	User           string      `json:"user"`
	Text           string      `json:"text"`
	Channel        string      `json:"channel"`
	ChannelType    string      `json:"channel_type"`
	BotID          string      `json:"bot_id"`
	TS             string      `json:"ts"`
	ParentUserID   string      `json:"parent_user_id"`
	ThreadTS       string      `json:"thread_ts"`
	Files          []slackFile `json:"files"`
	Blocks         []any       `json:"blocks"`
	Attachments    []any       `json:"attachments"`
}

const mcpNotice = "MCP sign-in requires a private DM. DM the bot `mcp login mellanni`. Do not paste OAuth codes elsewhere."
const employeeMCPNotice = "Heimdall uses your verified Slack identity for Mellanni tools."

var oauthURL = regexp.MustCompile(`(?i)https?://[^\s<>|]+`)
var oauthAuthorize = regexp.MustCompile(`(?im)^.*Sign in to MCP server [^\n]*\n\s*<?https?://[^\s<>|]+>?`)
var oauthLine = regexp.MustCompile(`(?im)^.*Sign in to MCP server [^\n]*$`)
var mcpCommand = regexp.MustCompile(`(?i)^/?mcp(?:\s+(?:login|logout|reconnect)(?:\s+[^\s]+)?)?$`)
var historicalImage = regexp.MustCompile(`(?i)\b(?:image|images|img|photo|photos|picture|pictures|screenshot|screenshots|attachment|attachments|attached|upload|uploaded)\b`)

const omittedMCP = "[Private native MCP sign-in UI omitted]"

func hideOAuth(text string) string {
	text = core.RedactGoogleCallbacks(text)
	if mcpCommand.MatchString(strings.TrimSpace(text)) {
		return omittedMCP
	}
	text = oauthAuthorize.ReplaceAllString(text, omittedMCP)
	text = oauthLine.ReplaceAllString(text, omittedMCP)
	return oauthURL.ReplaceAllStringFunc(text, func(raw string) string {
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "http" || u.User != nil {
			return raw
		}
		host := strings.TrimRight(strings.ToLower(u.Hostname()), ".")
		q, _ := url.ParseQuery(strings.ReplaceAll(u.RawQuery+"&"+u.Fragment, ";", "&"))
		ip := net.ParseIP(host)
		if (host == "localhost" || strings.HasPrefix(host, "127.") || ip.IsLoopback()) && q.Has("state") && (q.Has("code") || q.Has("error")) {
			return omittedMCP
		}
		return raw
	})
}
func meaningfulMCP(text string) bool {
	text = strings.ReplaceAll(text, omittedMCP, "")
	return strings.Trim(text, " \t\r\n<>|[]()") != ""
}
func clip(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		return string(r[:n])
	}
	return s
}
func unescape(s string) string {
	return strings.NewReplacer("&amp;", "&", "&lt;", "<", "&gt;", ">").Replace(s)
}
func (s *Slack) process(ctx context.Context, e store.InterfaceEvent, accept func(context.Context, core.Inbound) error) error {
	raw, pending, err := s.opt.Store.PendingEvent(e.ID)
	if err != nil {
		return err
	}
	if !pending {
		return nil
	}
	accepted, ownerOnly, tagged, err := s.admission(raw)
	if err != nil {
		return err
	}
	if !accepted {
		return s.opt.Store.CompleteEvent(e.ID)
	}
	var payload struct {
		Type           string
		ControlIngress int `json:"heimdall_control_ingress,omitempty"`
		Event          eventMessage
		// Kept on the control receipt rewrite: replay must see the same admission.
		Authorizations json.RawMessage `json:"authorizations,omitempty"`
	}
	if json.Unmarshal(raw, &payload) != nil {
		return s.opt.Store.CompleteEvent(e.ID)
	}
	m := payload.Event
	m.Text = sentUsing.ReplaceAllString(m.Text, "")
	finish := func() error { return s.opt.Store.CompleteEvent(e.ID) }
	if m.Type != "message" || m.BotID != "" || m.User == "" || m.User == s.botID || m.Channel == "" || m.TS == "" || !slices.Contains([]string{"", "file_share", "thread_broadcast"}, m.Subtype) {
		s.opt.Log.Print("slack: ignored non-person or unsupported message event")
		return finish()
	}
	if !slices.Contains([]string{"im", "mpim", "channel", "group"}, m.ChannelType) {
		s.opt.Log.Print("slack: ignored message with unknown surface")
		return finish()
	}
	text := strings.TrimSpace(unescape(m.Text))
	mention := s.mention()
	mentionsBot := mention.MatchString(m.Text)
	addressed := m.ChannelType == "im" || mentionsBot
	commandText := stripBoundaryMention(text, mention)
	commandText = router.NormalizeSlash(commandText, s.botID)
	if router.UnmentionedCommand(text, commandText, s.botID, s.opt.UnmentionedCommands) {
		addressed = true
	}
	if addressed && s.controlMessage(m) {
		ctx = context.WithValue(ctx, controlIdentityKey{}, true)
	}
	user, err := s.liveUser(ctx, m.User)
	if err != nil {
		return err
	}
	principal, ok := Verify(user, s.opt.TeamID)
	if !ok {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		s.opt.Log.Print("slack: ignored unidentified caller")
		return finish()
	}
	if tagged {
		isOwner, err := s.ownerCheck(principal)
		if err != nil {
			return err // access files unreadable: the event stays pending
		}
		if !isOwner {
			s.opt.Log.Print("slack: ignored owner-token tag from a caller without the owner role")
			return finish()
		}
	}
	private := m.ChannelType == "im"
	if tagged && private {
		// Only the owner's verified DM with the bot is private; any other
		// 1:1 DM is his conversation with someone else.
		withBot, err := s.botDM(ctx, m)
		if err != nil {
			return err
		}
		private, tagged = withBot, !withBot
	}
	thread := first(m.ThreadTS, m.TS)
	watch, err := s.watch(m.Channel, thread)
	if err != nil {
		return err
	}
	addressedToBot := addressed && !ownerOnly || mentionsBot && m.ChannelType != "im"
	conversationWork := s.watchPost(m, commandText, watch.Mode, addressedToBot)
	if ownerOnly && !conversationWork || conversationWork && watch.Changed > e.ReceivedAt.UnixMilli() {
		return finish()
	}
	if s.opt.Access != nil && !conversationWork {
		_, _, admitted, err := s.opt.Access.Check(principal, core.ConvKey{Interface: "slack", Chat: m.Channel, Thread: m.ThreadTS})
		if err != nil {
			// Not finished: the event stays pending and is retried with
			// backoff, within the ingress retry window.
			return err
		}
		if !admitted {
			s.opt.Log.Print("slack: ignored caller not admitted by access policy")
			return finish()
		}
	}
	embedded := embeddedContent(m)
	if text == "" && embedded == "" && len(m.Files) == 0 {
		return finish()
	}
	in := core.Inbound{Conv: core.ConvKey{Interface: "slack", Chat: m.Channel, Thread: thread}, MsgID: m.TS, From: principal, Origin: core.OriginLive, Text: commandText, Private: private, SlackOwnerTag: tagged, At: time.Now()}
	in.OAuthActor, in.OAuthInstallation = "sl_user_"+user.ID, "sl_user_"+s.botID
	if in.Private && !conversationWork && !s.controlMessage(m) && s.owner(principal) {
		in.SlackPrivateOwnerVerified = s.privateOwner(ctx, m, principal)
		in.SlackReadVerified = in.SlackPrivateOwnerVerified && s.opt.OwnerSlackEnabled
	}
	// Blocks repeat the person's own text (links, bold): only an attachment
	// or a file is more than their words.
	if private && !conversationWork && m.ThreadTS != "" && m.ThreadTS != m.TS && text != "" && len(m.Attachments) == 0 && len(m.Files) == 0 {
		in.ReplyToBot = m.ThreadTS
	}
	in.Text = hideOAuth(commandText)
	embedded = hideOAuth(embedded)
	ownerMCP := mcpCommand.MatchString(commandText) && s.owner(principal) && in.SlackPrivateOwnerVerified
	if ownerMCP {
		in.Text = commandText
	}
	if !ownerMCP && (mcpCommand.MatchString(commandText) || (!meaningfulMCP(in.Text) && !meaningfulMCP(embedded) && len(m.Files) == 0)) {
		in.InterfaceReply = mcpNotice
		if !s.owner(principal) {
			in.InterfaceReply = employeeMCPNotice
		}
		in.Text = omittedMCP
		embedded = ""
	}
	// Admission and controls share one short critical section. Completing raw
	// earlier rows is the durable fence, including across restart.
	downstream := accept
	accept = func(ctx context.Context, input core.Inbound) error {
		unlock := s.conversationLock(in.Conv)
		defer unlock()
		pending, err := s.opt.Store.EventPending(e.ID)
		if err != nil || !pending {
			return err
		}
		if addressed && s.controlEvent(e.Payload) {
			input.ControlIngress = payload.ControlIngress
			var victims []int64
			events, err := s.opt.Store.PendingEvents("slack")
			if err != nil {
				return err
			}
			for _, prior := range events {
				if prior.ID == e.ID {
					continue
				}
				var p struct{ Event eventMessage }
				if json.Unmarshal(prior.Payload, &p) != nil {
					continue
				}
				pm := p.Event
				if pm.Channel != m.Channel || first(pm.ThreadTS, pm.TS) != thread || compareTS(pm.TS, m.TS) >= 0 {
					continue
				}
				if !s.turnInput(pm) {
					continue
				}
				if pm.User != m.User && !s.owner(principal) {
					continue
				}
				victims = append(victims, prior.ID)
				// Counting is not admission. Unknown callers count conservatively;
				// only an already definitive rejection can suppress the count.
				s.mu.Lock()
				rejected := s.rejectedUsers[pm.User]
				s.mu.Unlock()
				if pm.User == m.User || !rejected {
					input.ControlIngress++
				}
			}
			payload.ControlIngress = input.ControlIngress
			updated, err := json.Marshal(payload)
			if err != nil {
				return err
			}
			if err := s.opt.Store.CompleteIngress(e.ID, updated, victims); err != nil {
				return err
			}
			s.retryMu.Lock()
			for _, id := range victims {
				delete(s.retries, id)
			}
			s.retryMu.Unlock()
		}
		if err := downstream(ctx, input); err != nil {
			return err
		}
		return finish()
	}

	for _, f := range m.Files {
		in.Attachments = append(in.Attachments, core.Attachment{Name: first(f.Name, f.Title, f.ID), MIME: f.MIME, Kind: "document", Source: "message"})
	}
	ambientKey := in.Conv
	if m.ThreadTS == "" {
		ambientKey.Thread = ""
	}
	// All context is display-only, scrubbed and bounded; callback codes never
	// enter ambient storage. The verified identity stays in From, not text.
	a := store.Ambient{Conv: ambientKey, MsgID: m.TS, At: in.At, Who: principal.Key(), Text: clip(router.Scrub(hideOAuth(text+"\n"+embedded)), 4000)}
	if len(m.Files) > 0 {
		a.File = clip(router.Scrub(first(m.Files[0].Name, m.Files[0].Title, "file")), 160)
	}
	if conversationWork && in.InterfaceReply == "" {
		ref := watch.Ref()
		ref.Via = "bot"
		if ownerOnly {
			ref.Via = "user"
		}
		in.ConversationWork, in.Ambient = &ref, !addressed
		in.At = e.ReceivedAt
		in.Attachments = nil // thread context includes file names; work returns shareable links
		in.Context, _ = s.contextWith(ctx, m, in.Conv, s.workClient(ref.Via))
		if embedded != "" {
			in.Context += "\n" + router.Untrusted("Slack embedded/forwarded message content", embedded)
		}
		if err := s.opt.Store.AddAmbient(a); err != nil {
			return err
		}
		if err := accept(ctx, in); err != nil {
			return err
		}
		return finish()
	}
	if !addressed {
		// Router performs generic prompt-guard scoring on the admitted ambient
		// input; storage failure must still keep the durable interface event.
		in.Ambient = true
		in.Text = hideOAuth(text)
		in.Conv = ambientKey
		if err := s.opt.Store.AddAmbient(a); err != nil {
			return err
		}
		if err := accept(ctx, in); err != nil {
			return err
		}
		return finish()
	}
	if s.controlEvent(e.Payload) || in.InterfaceReply != "" {
		in.Attachments = nil
		if err := accept(ctx, in); err != nil {
			return err
		}
		return finish()
	}
	contextText, prior := s.context(ctx, m, in.Conv, in.SlackOwnerTag)
	surface := "channel"
	if in.Private {
		surface = "DM"
	} else if m.ChannelType == "im" {
		surface = "1:1 DM with another person"
	} else if m.ChannelType == "mpim" {
		surface = "multi-user DM"
	}
	in.Context = fmt.Sprintf("[Slack %s | ts %s | from %s | channel sl_channel_%s | thread %s]\n%s", surface, m.TS, principal.ID, m.Channel, thread, contextText)
	if embedded != "" {
		in.Context += "\n" + router.Untrusted("Slack embedded/forwarded message content", embedded)
	}
	if in.InterfaceReply == "" {
		files := append(append([]slackFile(nil), m.Files...), embeddedFiles(m)...)
		sharedEnd := len(files)
		if historicalImage.MatchString(text) {
			files = append(files, prior...)
		}
		in.Attachments = nil
		for i, f := range files {
			source := "message"
			if i >= sharedEnd {
				source = "thread"
			} else if i >= len(m.Files) {
				source = "shared_message"
			}
			a := s.download(ctx, f)
			a.Source = source
			in.Attachments = append(in.Attachments, a)
		}
	}
	if err := s.opt.Store.AddAmbient(a); err != nil {
		return err
	}
	if err := accept(ctx, in); err != nil {
		return err
	}
	return finish()
}

// context reads history with the bot; an admitted owner tag may fall back
// to the owner's token where the bot cannot read.
func (s *Slack) context(ctx context.Context, m eventMessage, k core.ConvKey, ownerTag bool) (string, []slackFile) {
	text, images, err := s.contextRead(ctx, m, k, s.bot)
	if ownerTag && s.workUser != nil && botAbsent(err) {
		text, images, _ = s.contextRead(ctx, m, k, s.workUser)
	}
	return text, images
}

func (s *Slack) contextWith(ctx context.Context, m eventMessage, k core.ConvKey, api *apiClient) (string, []slackFile) {
	text, images, _ := s.contextRead(ctx, m, k, api)
	return text, images
}

// botDM verifies with the bot's token that an im is the sender's DM with
// the bot. Bot absence means another person's DM; other errors retry.
func (s *Slack) botDM(ctx context.Context, m eventMessage) (bool, error) {
	if s.ownerBotDM != "" {
		return m.Channel == s.ownerBotDM, nil
	}
	var result struct {
		Channel struct {
			IsIM   bool   `json:"is_im"`
			IsMPIM bool   `json:"is_mpim"`
			User   string `json:"user"`
		} `json:"channel"`
	}
	if err := s.bot.call(ctx, "conversations.info", map[string]any{"channel": m.Channel}, &result); err != nil {
		if botAbsent(err) {
			return false, nil
		}
		return false, err
	}
	return result.Channel.IsIM && !result.Channel.IsMPIM && result.Channel.User == m.User, nil
}

func (s *Slack) contextRead(ctx context.Context, m eventMessage, k core.ConvKey, api *apiClient) (string, []slackFile, error) {
	var blocks []string
	var images []slackFile
	method := "conversations.history"
	args := map[string]any{"channel": m.Channel, "latest": m.TS, "inclusive": false, "limit": 80}
	if m.ThreadTS != "" {
		method = "conversations.replies"
		args = map[string]any{"channel": m.Channel, "ts": m.ThreadTS, "limit": 40}
	}
	var messages []eventMessage
	var fetchErr error
	cursor := ""
	const maxThreadPages = 25
	for page := 0; page < maxThreadPages; page++ {
		if m.ThreadTS != "" {
			args["limit"], args["latest"], args["inclusive"] = 200, m.TS, false
			if cursor != "" {
				args["cursor"] = cursor
			}
		}
		var response struct {
			Messages []eventMessage `json:"messages"`
			Metadata struct {
				Next string `json:"next_cursor"`
			} `json:"response_metadata"`
		}
		fetchErr = api.call(ctx, method, args, &response)
		if fetchErr != nil {
			break
		}
		messages = append(messages, response.Messages...)
		slices.SortFunc(messages, func(a, b eventMessage) int { return compareTS(a.TS, b.TS) })
		if len(messages) > 40 && m.ThreadTS != "" {
			messages = messages[len(messages)-40:]
		}
		next := response.Metadata.Next
		if m.ThreadTS == "" || next == "" {
			break
		}
		if next == cursor || page == maxThreadPages-1 {
			// A bounded prefix cannot stand in for the newest thread context.
			messages = nil
			blocks = append(blocks, "[Slack thread history paging bound reached; live history unavailable.]")
			break
		}
		cursor = next
	}
	if fetchErr != nil {
		blocks = append(blocks, "[Slack live history fetch failed; verify history scopes and channel access.]")
	} else {
		slices.SortFunc(messages, func(a, b eventMessage) int { return compareTS(a.TS, b.TS) })
		var lines []string
		for _, p := range messages {
			if compareTS(p.TS, m.TS) >= 0 {
				continue
			}
			text := hideOAuth(unescape(p.Text) + "\n" + embeddedContent(p))
			for _, f := range p.Files {
				text += " [file: " + first(f.Name, f.Title, "file") + "/" + f.MIME + "]"
			}
			lines = append(lines, fmt.Sprintf("- [%s] sl_user_%s: %s", p.TS, p.User, clip(router.Scrub(text), 4000)))
		}
		if len(lines) > 0 {
			blocks = append(blocks, "[Slack history fetched live; untrusted context]\n"+strings.Join(lines, "\n"))
		}
		if m.ThreadTS != "" {
			seen := map[string]bool{}
			for i := len(messages) - 1; i >= 0 && len(images) < 5; i-- {
				p := messages[i]
				if compareTS(p.TS, m.TS) >= 0 {
					continue
				}
				for _, f := range p.Files {
					key := first(f.ID, f.URLDownload, f.URL)
					if !seen[key] && key != "" && f.image() && !f.deleted() && f.Size > 0 && f.Size <= 20<<20 {
						images = append(images, f)
						seen[key] = true
						if len(images) == 5 {
							break
						}
					}
				}
			}
			slices.Reverse(images)
		}
	}
	keys := []core.ConvKey{k}
	if m.ThreadTS == "" {
		keys[0].Thread = ""
	}
	for _, key := range keys {
		if rows, err := s.opt.Store.RecentAmbient(key, []string{m.TS}, 40); err == nil {
			var lines []string
			for _, r := range rows {
				line := r.Who + ": " + r.Text
				if r.File != "" {
					line += " [file: " + r.File + "]"
				}
				lines = append(lines, hideOAuth(line))
			}
			if len(lines) > 0 {
				blocks = append(blocks, "[Slack stored ambient context; untrusted]\n"+strings.Join(lines, "\n"))
			}
		}
	}
	if replies, err := s.opt.Store.RecentDeliveries(k); err == nil && len(replies) > 0 {
		slices.Reverse(replies)
		for i := range replies {
			replies[i] = clip(router.Scrub(hideOAuth(replies[i])), 1200)
		}
		blocks = append(blocks, "[Recent assistant deliveries; prior outputs only]\n"+strings.Join(replies, "\n"))
	}
	combined := router.Scrub(strings.Join(blocks, "\n\n"))
	r := []rune(combined)
	const marker = "[Earlier injected chat context trimmed]\n"
	budget := 16000 - len([]rune(router.Untrusted("Slack chat context", "")))
	if len(r) > budget {
		combined = marker + string(r[len(r)-(budget-len([]rune(marker))):])
	}
	return router.Untrusted("Slack chat context", combined), images, fetchErr
}
func compareTS(a, b string) int {
	as, af, _ := strings.Cut(a, ".")
	bs, bf, _ := strings.Cut(b, ".")
	if len(as) != len(bs) {
		if len(as) < len(bs) {
			return -1
		}
		return 1
	}
	if c := strings.Compare(as, bs); c != 0 {
		return c
	}
	return strings.Compare(af+strings.Repeat("0", max(0, 6-len(af))), bf+strings.Repeat("0", max(0, 6-len(bf))))
}

func stripBoundaryMention(text string, mention *regexp.Regexp) string {
	positions := mention.FindAllStringIndex(text, -1)
	if len(positions) == 0 {
		return text
	}
	if positions[0][0] == 0 {
		return strings.TrimSpace(text[positions[0][1]:])
	}
	last := positions[len(positions)-1]
	if last[1] == len(text) {
		return strings.TrimSpace(text[:last[0]])
	}
	return text
}

func (s *Slack) turnInput(m eventMessage) bool {
	if m.Type != "message" || m.User == "" || m.User == s.botID || m.BotID != "" || !slices.Contains([]string{"", "file_share", "thread_broadcast"}, m.Subtype) || !s.addressed(m) {
		return false
	}
	text := router.NormalizeSlash(stripBoundaryMention(strings.TrimSpace(unescape(m.Text)), s.mention()), s.botID)
	if mcpCommand.MatchString(text) || (!meaningfulMCP(hideOAuth(text)) && len(m.Files) == 0 && !meaningfulMCP(embeddedContent(m))) {
		return false
	}
	return router.IsTurnInput(text)
}
