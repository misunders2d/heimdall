package router

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/misunders2d/heimdall/internal/core"
	"github.com/misunders2d/heimdall/internal/store"
)

// Delivery failover (owner, 2026-12-10): an owner's reply whose destination
// failed for good is copied, with a note saying so, to the owner's own
// private chats: their Slack DM with the bot first (so !work answers as the
// Slack creator), then their Telegram one. Rows are marked when they are
// stored (core.Outbound.Failover): durable task notices, an owner turn's
// reply and its files. Employee and Slack watch rows never are.

// failoverOrder is the platforms a copy is tried on, in order.
var failoverOrder = []string{core.PlatformSlack, core.PlatformTelegram}

// failoverRetry is how soon a failed row is tried again when its owner
// cannot be checked (access files unreadable).
const failoverRetry = time.Minute

// failover is the owner a turn's replies may fail over to; nobody for an
// employee's turn and for one that writes to no chat of its own (a review).
func (t *turn) failover() core.Principal {
	if t.role != core.RoleOwner || t.review != nil {
		return core.Principal{}
	}
	return t.from
}

// failed records row's permanent failure, with its private copy if there is
// somewhere left to send one, or else the line saying its file is lost
// (visible where it was last tried), in one transaction. The row's file goes
// only when no copy needs it.
func (r *Router) failed(row store.OutboundRow, cause error, msg string) error {
	copies, err := r.privateCopy(row, cause)
	if err != nil {
		r.log.Printf("reply %d to %s: no private copy yet: %v", row.ID, row.Conv, err)
		return r.store.Retry(row.ID, time.Now().Add(failoverRetry), msg)
	}
	var lost []core.Outbound
	if len(copies) == 0 && row.File != nil && row.FailsOver() && !errors.Is(cause, core.ErrFileMaybeSent) {
		lost = []core.Outbound{{Conv: row.Conv, ReplyTo: row.ReplyTo, SlackOwnerTag: row.SlackOwnerTag, PrivateTo: row.PrivateTo,
			Text: "⚠ A file could not be delivered. — heimdall"}}
	}
	if err := r.store.FailOver(row.ID, msg, copies, lost...); err != nil {
		return err
	}
	if len(copies) == 0 {
		if row.File != nil {
			os.Remove(row.File.Path)
		}
		r.wake(row.Conv.Interface)
		return nil
	}
	r.log.Printf("reply %d to %s: private copy queued for %s", row.ID, row.Conv, copies[0].Conv)
	r.wake(copies[0].Conv.Interface)
	return nil
}

// privateCopy builds row's copy for the next private chat of its owner that
// has not failed yet; none when row is not eligible or every chat was
// tried. The error means the owner cannot be checked now.
func (r *Router) privateCopy(row store.OutboundRow, cause error) ([]core.Outbound, error) {
	if !row.FailsOver() ||
		errors.Is(cause, core.ErrSlackWatchRevoked) || errors.Is(cause, core.ErrSlackOwnerReplied) || errors.Is(cause, core.ErrFileMaybeSent) ||
		row.Text == "" && row.File == nil { // reactions belong to their own chat
		return nil, nil
	}
	who, ok := row.FailoverOwner()
	if !ok {
		return nil, nil
	}
	chats, err := r.store.PrivateChats()
	if err != nil {
		return nil, err
	}
	bound := make([]core.Principal, len(chats))
	for i, c := range chats {
		bound[i] = c.Principal
	}
	owner, err := r.opt.Access.OwnerIdentities(who, bound)
	if err != nil {
		return nil, err
	}
	tried := append(slices.Clone(row.Tried), place(row.Conv))
	for _, platform := range failoverOrder {
		for _, p := range owner {
			if p.Platform != platform || r.ifaces[platform] == nil {
				continue
			}
			to := chats[slices.Index(bound, p)].Conv
			if slices.Contains(tried, place(to)) {
				continue
			}
			out := r.copyTo(to, row, tried, cause)
			out.PrivateTo = p.Key()
			return r.splitCaptions([]core.Outbound{out}), nil
		}
	}
	return nil, nil
}

// copyTo is row rewritten for the private chat to. Nothing that belongs to
// the original conversation goes along: no thread, reply target, reactions,
// owner tag, or turn (its status message there stays the turn's own).
func (r *Router) copyTo(to core.ConvKey, row store.OutboundRow, tried []string, cause error) core.Outbound {
	where, why := row.Conv.Interface+" "+row.Conv.Chat, strings.Join(strings.Fields(r.scrub(cause.Error())), " ")
	if c := []rune(why); len(c) > 200 {
		why = string(c[:200]) + "…"
	}
	out := core.Outbound{Conv: to, Window: row.Window, Formatted: row.Formatted, Failover: row.Failover, FailoverMember: row.FailoverMember, FailoverTeam: row.FailoverTeam, Tried: tried, Question: row.Question}
	if row.Formatted || row.File != nil { // markup: ids and errors stay literal
		where, why = code(where), code(why)
	}
	note := fmt.Sprintf("⚠ Could not deliver this to %s: %s. Private copy. — heimdall", where, why)
	if row.File != nil {
		f := *row.File
		f.Caption = strings.TrimSpace(note + "\n\n" + f.Caption)
		out.File = &f
		return out
	}
	out.Text = note + "\n\n" + row.Text
	return out
}

// PrivateChecker is an optional Interface whose private chats can change
// hands. CheckPrivate reports, now, whether chat is still the bot's private
// chat with key, an owner: a PermanentError when not, any other error when
// it cannot be known yet.
type PrivateChecker interface {
	CheckPrivate(ctx context.Context, key, chat string) error
}

// checkPrivate is that check, right before a row bound to a private chat
// (core.Outbound.PrivateTo) is sent.
func checkPrivate(ctx context.Context, i Interface, out core.Outbound) error {
	if c, ok := i.(PrivateChecker); ok && out.PrivateTo != "" {
		return c.CheckPrivate(ctx, out.PrivateTo, out.Conv.Chat)
	}
	return nil
}

func code(s string) string { return "`" + strings.ReplaceAll(s, "`", "'") + "`" }

// place is a conversation's chat, whatever the thread: a chat that failed
// is not tried again under another thread.
func place(k core.ConvKey) string {
	return core.ConvKey{Interface: k.Interface, Chat: k.Chat}.String()
}
