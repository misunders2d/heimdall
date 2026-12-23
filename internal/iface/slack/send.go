package slack

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/misunders2d/heimdall/internal/core"
	"github.com/misunders2d/heimdall/internal/router"
)

func metadata(id, event string) map[string]any {
	return map[string]any{"event_type": event, "event_payload": map[string]string{"delivery_id": id}}
}
func (s *Slack) findDelivery(ctx context.Context, k core.ConvKey, id, event string, oldest ...string) (string, error) {
	return s.bot.findDelivery(ctx, k, id, event, oldest...)
}

func (api *apiClient) findDelivery(ctx context.Context, k core.ConvKey, id, event string, oldest ...string) (string, error) {
	cursor := ""
	for page := 0; page < 100; page++ {
		args := map[string]any{"channel": k.Chat, "ts": k.Thread, "include_all_metadata": true, "limit": 100, "cursor": cursor}
		// The stable thread root is a lower bound for every final part, across
		// arbitrarily delayed retries. Slack timestamps are epoch seconds.
		if k.Thread != "" {
			args["oldest"] = k.Thread
		}
		if len(oldest) > 0 && oldest[0] != "" {
			args["oldest"] = oldest[0]
		}
		var result struct {
			Messages []struct {
				TS       string `json:"ts"`
				Metadata struct {
					Type    string `json:"event_type"`
					Payload struct {
						ID string `json:"delivery_id"`
					} `json:"event_payload"`
				} `json:"metadata"`
			} `json:"messages"`
			Meta struct {
				Cursor string `json:"next_cursor"`
			} `json:"response_metadata"`
		}
		method := "conversations.replies"
		if k.Thread == "" {
			method = "conversations.history"
			delete(args, "ts")
		}
		if err := api.call(ctx, method, args, &result); err != nil {
			return "", err
		}
		for _, m := range result.Messages {
			if m.Metadata.Type == event && m.Metadata.Payload.ID == id {
				return m.TS, nil
			}
		}
		next := strings.TrimSpace(result.Meta.Cursor)
		if next == "" {
			return "", nil
		}
		if next == cursor {
			return "", errors.New("slack: repeated history cursor")
		}
		cursor = next
	}
	return "", errors.New("slack: reconciliation page limit reached")
}
func (s *Slack) Send(ctx context.Context, out core.Outbound) error {
	if err := s.await(ctx); err != nil {
		return err
	}
	if out.File != nil {
		var err error
		if out.File.MaybeSent {
			err = uploadUncertainError{errors.New("slack: file upload completion uncertain")}
		} else {
			err = s.upload(ctx, out)
		}
		// Nothing was posted and a later try may work: the row and its file
		// stay queued.
		var retry uploadRetryError
		if errors.As(err, &retry) {
			return retry.error
		}
		if err != nil {
			// The file may be posted: it is never sent again, here or to a
			// private chat. Marked before the warning is tried, so that a
			// retry, even after a restart, only warns.
			uncertain := errors.As(err, new(uploadUncertainError))
			if !uncertain && out.FailsOver() {
				return uploadFailed(err)
			}
			warning := out
			warning.File = nil
			warning.Text = "File upload failed: " + safeFilename(out.File.Name) + ": " + uploadReason(err)
			var markErr error
			if uncertain {
				if !out.File.MaybeSent {
					markErr = s.opt.Store.FileMaybeSent(out.ID)
				}
				warning.Text = "File upload completion uncertain: " + safeFilename(out.File.Name) + ": " + uploadReason(err)
			}
			warning.Formatted = false
			warning.TurnID = 0
			sent := s.sendText(ctx, warning)
			if sent == nil {
				return nil
			}
			if uncertain {
				if markErr != nil {
					sent = router.PermanentError{Err: errors.Join(sent, markErr)}
				}
				return fmt.Errorf("%w: %w", core.ErrFileMaybeSent, sent)
			}
			if errors.As(err, new(router.PermanentError)) && !errors.As(sent, new(router.PermanentError)) {
				return sent
			}
		}
		return err
	}
	s.mu.Lock()
	u := s.progress[out.TurnID]
	s.mu.Unlock()
	if u != nil {
		select {
		case <-u.done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if out.Text != "" {
		if err := s.sendText(ctx, out); err != nil {
			s.mu.Lock()
			delete(s.progress, out.TurnID)
			s.mu.Unlock()
			return err
		}
	}
	var failures, absent atomic.Int32
	var reactions sync.WaitGroup
	for _, r := range out.Reactions {
		reactions.Add(1)
		go func() {
			defer reactions.Done()
			err := s.bot.call(ctx, "reactions.add", map[string]string{"channel": out.Conv.Chat, "timestamp": r.MsgID, "name": r.Emoji}, nil)
			if err != nil {
				var ae *apiError
				if !errors.As(err, &ae) || ae.Code != "already_reacted" {
					failures.Add(1)
					if botAbsent(err) {
						absent.Add(1)
					}
					s.opt.Log.Print("slack: reaction delivery failed")
				}
			}
		}()
	}
	reactions.Wait()
	if out.Text == "" && failures.Load() > 0 {
		warning := out
		warning.Reactions = nil
		warning.Text = "Could not confirm Slack reaction delivery."
		warning.Formatted = false
		if s.ownerTagRoute(out) && failures.Load() == absent.Load() {
			// Where only the owner's token may post, the reaction becomes text.
			var emoji []string
			for _, r := range out.Reactions {
				emoji = append(emoji, ":"+r.Emoji+":")
			}
			warning.Text = strings.Join(emoji, " ")
		} else {
			s.setDeliveryStatus(ctx, out, "could not complete this request. Could not confirm Slack reaction delivery.")
		}
		if err := s.sendText(ctx, warning); err != nil {
			return err
		}
	}
	if out.TurnID != 0 {
		return s.cleanupStatus(ctx, out, out.Text == "" && len(out.Reactions) > 0 && failures.Load() == 0)
	}
	return nil
}
func botAbsent(err error) bool {
	var ae *apiError
	return errors.As(err, &ae) && (ae.Code == "channel_not_found" || ae.Code == "not_in_channel" || ae.Code == "no_permission")
}

func (s *Slack) sendText(ctx context.Context, out core.Outbound) error {
	return s.sendTextVia(ctx, out, false, 0)
}

// ownerTagRoute: the reply answers an admitted owner tag (persisted with the
// row), so the owner's token may stand in where the bot is absent.
func (s *Slack) ownerTagRoute(out core.Outbound) bool {
	return out.SlackOwnerTag && out.SlackOwnerMention == "" && s.workUser != nil
}

// ownerReroute: where the bot is absent, a reply to the owner's admitted bot
// tag goes out through his token, attributed, from part from on. The owner
// role is re-read with the bot token first; otherwise, and for every other
// reply, the bot error keeps its normal handling.
func (s *Slack) ownerReroute(ctx context.Context, out core.Outbound, asOwner bool, from int, err error) (bool, error) {
	if asOwner || !s.ownerTagRoute(out) || !botAbsent(err) {
		return false, nil
	}
	if owner, checkErr := s.workOwnerLive(ctx); checkErr != nil || !owner {
		return checkErr != nil, checkErr
	}
	return true, s.sendTextVia(ctx, out, true, from)
}

// workOwnerLive re-reads the work owner's identity and role with the bot
// token. false is a definite answer that he is not the owner; an error is a
// lookup or access read that may succeed later.
func (s *Slack) workOwnerLive(ctx context.Context) (bool, error) {
	user, err := s.liveUser(ctx, s.opt.WorkOwnerID)
	if err != nil {
		if errors.As(err, new(router.PermanentError)) {
			return false, nil
		}
		return false, err
	}
	p, ok := Verify(user, s.opt.TeamID)
	if !ok {
		return false, nil
	}
	return s.ownerCheck(p)
}

// uploadRetryError marks an upload that stopped before its completion call,
// so nothing was posted, for a reason that may pass: the router retries it.
type uploadRetryError struct{ error }

func (e uploadRetryError) Unwrap() error { return e.error }

// uploadUncertainError marks an upload whose completion call was sent but not
// clearly answered: Slack may have posted the file, so it is never redone.
type uploadUncertainError struct{ error }

func (e uploadUncertainError) Unwrap() error { return e.error }

// sendTextVia posts parts from index from on; earlier parts are delivered.
func (s *Slack) sendTextVia(ctx context.Context, out core.Outbound, asOwner bool, from int) error {
	if out.Window != nil {
		if err := out.Window.Validate(); err != nil {
			return err
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, out.Window.EndAt(time.Now()))
		defer cancel() // includes pacer waits and API-internal 429 retries
	}
	text := router.Scrub(out.Text)
	if out.Formatted {
		text = mrkdwn(text)
	} else {
		text = escapeText(text)
	}
	api := s.bot
	if asOwner {
		api = s.workUser
	}
	var before []func() error
	if out.SlackOwnerMention != "" {
		watch, err := s.checkWatchDelivery(out)
		if err != nil {
			return err
		}
		api = s.workClient(out.SlackWatch.Via)
		if api == nil {
			return router.PermanentError{Err: errors.New("slack: owner-authorized delivery route is unavailable")}
		}
		if watch.Mode == core.SlackWatchAnswer {
			text = s.coverageNames(ctx, text)
		}
		before = append(before, func() error {
			if watch.Mode == core.SlackWatchAnswer && out.ReplyTo != "" {
				err := s.CheckSlackOwnerReply(ctx, out.Conv, out.ReplyTo, out.SlackWatch.Via)
				if errors.Is(err, core.ErrSlackOwnerReplied) {
					return router.PermanentError{Err: err}
				}
				if err != nil {
					return err
				}
			}
			_, err := s.checkWatchDelivery(out)
			return err
		})
	}
	parts := splitReply(text)
	if out.SlackOwnerMention != "" {
		for i := range parts {
			parts[i] = workAttribution(out.SlackOwnerMention) + "\n\n" + parts[i]
		}
	} else if asOwner {
		for i := range parts {
			parts[i] = mentionAttribution(s.opt.WorkOwnerID) + "\n\n" + parts[i]
		}
	}
	if out.Attempt > 0 && len(parts) > 1 {
		ts, err := api.findDelivery(ctx, out.Conv, strconv.FormatInt(out.ID, 10), "heimdall_reply", reconciliationOldest(out))
		if err != nil {
			if rerouted, rerr := s.ownerReroute(ctx, out, asOwner, from, err); rerouted {
				return rerr
			}
			return err
		}
		if ts != "" {
			out.SentAs(ts)
			return nil
		}
	}
	for index, part := range parts {
		if index < from {
			continue
		}
		id := strconv.FormatInt(out.ID, 10)
		if len(parts) > 1 {
			id += fmt.Sprintf("#%d", index+1)
		}
		// Reconcile each part before a router-driven resend. Fresh parts do
		// not depend on history availability; ambiguous posts reconcile below.
		if out.Attempt > 0 {
			ts, err := api.findDelivery(ctx, out.Conv, id, "heimdall_reply", reconciliationOldest(out))
			if err != nil {
				if rerouted, rerr := s.ownerReroute(ctx, out, asOwner, index, err); rerouted {
					return rerr
				}
				return err
			}
			if ts != "" {
				out.SentAs(ts)
				continue
			}
		}
		if index > 0 {
			if err := api.pause(ctx, s.partEvery); err != nil {
				return err
			}
		}
		// A delayed/partial logical reply retains its row/chunk IDs. Check the
		// generic delivery window before each post, including later chunks.
		if out.Window != nil {
			if err := out.Window.Validate(); err != nil {
				return err
			}
			at := time.Now()
			if out.Window.Next(at).After(at) {
				return errors.New("delivery window closed; remaining parts stay pending")
			}
		}
		args := map[string]any{"channel": out.Conv.Chat, "thread_ts": out.Conv.Thread, "text": part, "unfurl_links": false, "unfurl_media": false, "metadata": metadata(id, "heimdall_reply")}
		if out.Conv.Thread == "" {
			delete(args, "thread_ts")
		}
		var response struct {
			TS string `json:"ts"`
		}
		err := api.call(ctx, "chat.postMessage", args, &response, before...)
		if err == nil && response.TS != "" {
			out.SentAs(response.TS)
			continue
		}
		if err == nil {
			err = &apiError{Code: "missing_timestamp", Ambiguous: true}
		}
		var ae *apiError
		if errors.As(err, &ae) && ae.Ambiguous {
			found := false
			for _, delay := range []time.Duration{250 * time.Millisecond, 750 * time.Millisecond, 1500 * time.Millisecond} {
				if e := api.pause(ctx, delay); e != nil {
					return e
				}
				ts, _ := api.findDelivery(ctx, out.Conv, id, "heimdall_reply", reconciliationOldest(out))
				if ts != "" {
					out.SentAs(ts)
					found = true
					break
				}
			}
			if found {
				continue
			}
			s.setDeliveryStatus(ctx, out, "final delivery is uncertain. Check this thread before retrying.")
			return err // durable router retry remains at-least-once
		}
		if rerouted, rerr := s.ownerReroute(ctx, out, asOwner, index, err); rerouted {
			return rerr
		}
		// Clear rejection: preserve the complete answer in the existing status
		// when Slack can hold it. A separate whole-row receipt lets restart
		// reconciliation skip every part after this fallback, not just one chunk.
		var perm router.PermanentError
		if errors.As(err, &perm) && out.TurnID != 0 && len([]rune(text)) <= 40000 {
			if p, ok, _ := s.opt.Store.Progress(out.TurnID); ok && p.TS != "" {
				if updateErr := s.bot.call(ctx, "chat.update", map[string]any{"channel": p.Conv.Chat, "ts": p.TS, "text": text, "metadata": metadata(strconv.FormatInt(out.ID, 10), "heimdall_reply")}, nil); updateErr == nil {
					_ = s.opt.Store.DeleteProgress(out.TurnID)
					return nil
				}
			}
		}
		s.setDeliveryStatus(ctx, out, "could not complete this request. Final answer not sent.")
		return err
	}
	return nil
}

func (s *Slack) checkWatchDelivery(out core.Outbound) (core.SlackWatch, error) {
	w, err := s.watch(out.Conv.Chat, out.Conv.Thread)
	if err != nil {
		return w, err
	}
	if out.SlackOwnerMention != s.opt.WorkOwnerID || !slackMemberID.MatchString(out.SlackOwnerMention) ||
		(w.Mode != core.SlackWatchWork && w.Mode != core.SlackWatchAnswer) || !w.Matches(out.SlackWatch) {
		return w, router.PermanentError{Err: core.ErrSlackWatchRevoked}
	}
	return w, nil
}
func (s *Slack) setDeliveryStatus(ctx context.Context, out core.Outbound, message string) {
	if p, ok, _ := s.opt.Store.Progress(out.TurnID); ok && p.TS != "" {
		p.Phase = "delivery_failed"
		_ = s.opt.Store.SaveProgress(p)
		_ = s.bot.call(ctx, "chat.update", map[string]any{"channel": p.Conv.Chat, "ts": p.TS, "text": escapeText(s.name + " " + message)}, nil)
	}
}
func (s *Slack) cleanupStatus(ctx context.Context, out core.Outbound, reacted bool) error {
	p, ok, err := s.opt.Store.Progress(out.TurnID)
	if err != nil {
		return err
	}
	if !ok {
		s.mu.Lock()
		delete(s.progress, out.TurnID)
		s.mu.Unlock()
		return nil
	}
	if p.Phase == "done" && p.TS == "" && (s.opt.StatusUpdates == nil || *s.opt.StatusUpdates) {
		ts, findErr := s.findDelivery(ctx, p.Conv, fmt.Sprintf("progress-%d", p.Turn), "heimdall_progress")
		if findErr != nil || ts == "" {
			s.mu.Lock()
			delete(s.progress, out.TurnID)
			s.mu.Unlock()
			return nil
		}
		p.TS = ts
	}
	// A failed turn's reply says what happened: its status goes too, so the
	// thread shows one message, not a status and a reply.
	if (p.Phase == "done" || p.Phase == "delivery_failed" || p.Phase == "failed" || p.Phase == "needs_human") && p.TS != "" && (out.Text != "" || reacted) {
		err = s.bot.call(ctx, "chat.delete", map[string]string{"channel": p.Conv.Chat, "ts": p.TS}, nil)
		var ae *apiError
		if err != nil && (!errors.As(err, &ae) || ae.Code != "message_not_found") {
			message := s.name + " answered below."
			if reacted {
				message = s.name + " reacted to your message."
			}
			if e := s.bot.call(ctx, "chat.update", map[string]any{"channel": p.Conv.Chat, "ts": p.TS, "text": escapeText(message)}, nil); e != nil {
				s.opt.Log.Print("slack: final status cleanup degraded")
			}
		}
	}
	s.mu.Lock()
	delete(s.progress, out.TurnID)
	s.mu.Unlock()
	return s.opt.Store.DeleteProgress(out.TurnID)
}

const (
	slackReplyPartRunes  = 3200
	slackReplyTokenRunes = 3000
)

func splitReply(text string) []string {
	// Oversize Slack tokens degrade to escaped text before boundary selection.
	text = regexp.MustCompile(`<[^>]*>`).ReplaceAllStringFunc(text, func(token string) string {
		if len([]rune(token)) > slackReplyTokenRunes {
			return escapeText(token)
		}
		return token
	})
	var parts []string
	fence := ""
	prefix := ""
	for text != "" {
		runes := []rune(text)
		n := min(len(runes), slackReplyPartRunes-len([]rune(prefix)))
		if n < len(runes) {
			for _, sep := range []string{"\n\n", "\n", " "} {
				candidate := string(runes[:n])
				if at := strings.LastIndex(candidate, sep); at >= len(candidate)/2 {
					n = len([]rune(candidate[:at+len(sep)]))
					break
				}
			}
		}
		body := string(runes[:n])
		if n < len(runes) {
			if at := strings.LastIndex(body, "&"); at >= len(body)/2 && !strings.Contains(body[at:], ";") {
				n = len([]rune(body[:at]))
				body = string(runes[:n])
			}
			if at := strings.LastIndex(body, "<"); at >= 0 && !strings.Contains(body[at:], ">") {
				n = len([]rune(body[:at]))
				body = string(runes[:n])
			}
		}
		if n == 0 {
			n = min(len(runes), 3000)
			body = string(runes[:n])
		}
		for _, line := range strings.Split(body, "\n") {
			trim := strings.TrimSpace(line)
			if strings.HasPrefix(trim, "```") && strings.Count(trim, "```")%2 == 1 {
				if fence == "" {
					fence = clip(trim, 80)
				} else {
					fence = ""
				}
			}
		}
		part := prefix + body
		text = string(runes[n:])
		prefix = ""
		if fence != "" {
			part += "\n```"
			if text != "" {
				prefix = fence + "\n"
			}
		}
		parts = append(parts, part)
	}
	if len(parts) > 1 {
		for i := range parts {
			parts[i] += fmt.Sprintf("\n(%d/%d)", i+1, len(parts))
		}
	}
	return parts
}

func reconciliationOldest(out core.Outbound) string {
	if out.CreatedAt.IsZero() {
		return out.Conv.Thread
	}
	return fmt.Sprintf("%.6f", float64(out.CreatedAt.Add(-30*time.Second).UnixMicro())/1e6)
}
