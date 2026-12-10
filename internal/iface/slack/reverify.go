package slack

import (
	"context"
	"errors"
	"time"

	"github.com/misunders2d/heimdall/internal/core"
	"github.com/misunders2d/heimdall/internal/router"
	"github.com/misunders2d/heimdall/internal/scheduler"
)

// Reverify checks a scheduled job's Slack creator live at each fire
// (docs/scheduler.md §4), exactly as a message's sender: users.info for the
// creator's Slack user must return the same email, live and human, in the
// bot's own workspace. ok false refuses the run; an error is temporary.
func (s *Slack) Reverify(parent context.Context, p core.Principal) (scheduler.Verified, bool, error) {
	ctx, cancel := context.WithTimeout(parent, 15*time.Second)
	defer cancel()
	if err := s.await(ctx); err != nil {
		return scheduler.Verified{}, false, err
	}
	email := core.NormalizeEmail(p.Email)
	if p.Platform != core.PlatformSlack || email == "" || p.Team != s.opt.TeamID {
		return scheduler.Verified{}, false, nil
	}
	id := p.SlackUserID
	if id == "" {
		var found struct {
			User User `json:"user"`
		}
		if err := s.bot.call(ctx, "users.lookupByEmail", map[string]string{"email": email}, &found); err != nil {
			var ae *apiError
			if errors.As(err, &ae) && ae.Code == "users_not_found" {
				return scheduler.Verified{}, false, nil
			}
			return scheduler.Verified{}, false, err
		}
		id = found.User.ID
	}
	u, err := s.liveUser(ctx, id)
	if err != nil {
		return scheduler.Verified{}, false, err
	}
	live, ok := Verify(u, s.opt.TeamID)
	if !ok || live.Email != email {
		return scheduler.Verified{}, false, nil
	}
	return scheduler.Verified{Principal: live, OAuthActor: "sl_user_" + u.ID, OAuthInstallation: "sl_user_" + s.botID}, true, nil
}

// CheckPrivate reads live, before Heimdall writes to the owner key in chat,
// that key's email is still a member of this workspace and an owner, and that
// chat is the bot's own DM with that member (router.PrivateChecker). An
// account the owner left, whatever its email is now, is refused: that is the
// only permanent answer. Any error of the check itself, a Slack refusal such
// as missing_scope included, says nothing about the chat and is temporary.
func (s *Slack) CheckPrivate(ctx context.Context, key, chat string) error {
	if err := s.await(ctx); err != nil {
		return err
	}
	stale := router.PermanentError{Err: errors.New("slack: no longer the owner's private chat")}
	p, err := core.ParsePrincipalKey(key)
	if err != nil || p.Platform != core.PlatformSlack {
		return stale
	}
	p.Team = s.opt.TeamID
	v, live, err := s.Reverify(ctx, p)
	if err != nil {
		return indeterminate(err)
	}
	if !live {
		return stale
	}
	if owner, err := s.ownerCheck(v.Principal); err != nil {
		return indeterminate(err)
	} else if !owner {
		return stale
	}
	var dm struct {
		Channel struct {
			ID string `json:"id"`
		} `json:"channel"`
	}
	if err := s.bot.call(ctx, "conversations.open", map[string]string{"users": v.Principal.SlackUserID}, &dm); err != nil {
		return indeterminate(err)
	}
	if dm.Channel.ID == "" {
		return errors.New("slack: private chat unknown")
	}
	if dm.Channel.ID != chat {
		return stale
	}
	return nil
}

// indeterminate is err without its PermanentError marks.
func indeterminate(err error) error {
	for p := (router.PermanentError{}); errors.As(err, &p); {
		err = p.Err
	}
	return err
}
