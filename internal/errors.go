package internal

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/slack-go/slack"
)

// maxRateLimitWaits bounds how often one Slack call waits out a rate limit.
const maxRateLimitWaits = 5

// rateLimitMargin is kept free before the call's deadline when deciding whether a
// Retry-After wait fits.
const rateLimitMargin = 2 * time.Second

// rateLimitedError is a rate limit the call couldn't wait out within its deadline.
type rateLimitedError struct{ retryAfter time.Duration }

func (e *rateLimitedError) Error() string {
	return fmt.Sprintf("rate limited by Slack (ratelimited); retry after %s", e.retryAfter)
}

// withRateLimit runs fn, honouring Slack's Retry-After when the wait fits in ctx's
// deadline. Otherwise it returns a rateLimitedError with the wait, and the agent retries.
func withRateLimit(ctx context.Context, fn func() error) error {
	for i := 0; ; i++ {
		err := fn()
		var rl *slack.RateLimitedError
		if !errors.As(err, &rl) {
			return err
		}
		wait := rl.RetryAfter
		if wait <= 0 {
			wait = time.Second
		}
		if i >= maxRateLimitWaits {
			return &rateLimitedError{retryAfter: wait}
		}
		if dl, ok := ctx.Deadline(); ok && time.Until(dl) < wait+rateLimitMargin {
			return &rateLimitedError{retryAfter: wait}
		}
		t := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			t.Stop()
			return &rateLimitedError{retryAfter: wait}
		case <-t.C:
		}
	}
}

// slackErrorCode returns Slack's error code ("channel_not_found") for err, or "".
func slackErrorCode(err error) string {
	var se slack.SlackErrorResponse
	if errors.As(err, &se) {
		return se.Err
	}
	var sep *slack.SlackErrorResponse
	if errors.As(err, &sep) {
		return sep.Err
	}
	return ""
}

// describeError turns a Slack error into a message for the effect, telling the operator
// what to fix where Slack's code is known.
func describeError(err error, conversation string) string {
	var te *targetError
	if errors.As(err, &te) {
		return te.msg
	}
	var rl *rateLimitedError
	if errors.As(err, &rl) {
		return rl.Error()
	}
	code := slackErrorCode(err)
	switch code {
	case "":
		return err.Error()
	case "channel_not_found":
		return fmt.Sprintf("Slack channel %s not found (channel_not_found): check the target, or invite the bot if the channel is private", conversation)
	case "not_in_channel":
		return fmt.Sprintf("the bot is not in channel %s (not_in_channel): invite it, or grant chat:write.public for public channels", conversation)
	case "is_archived":
		return fmt.Sprintf("Slack channel %s is archived (is_archived)", conversation)
	case "missing_scope":
		var se slack.SlackErrorResponse
		if errors.As(err, &se) && se.Needed != "" {
			return fmt.Sprintf("the Slack bot token is missing scope %s (missing_scope)", se.Needed)
		}
		return "the Slack bot token is missing a scope (missing_scope)"
	case "invalid_auth", "not_authed", "token_revoked", "account_inactive":
		return fmt.Sprintf("the Slack bot token was rejected (%s)", code)
	case "users_not_found", "user_not_found":
		return fmt.Sprintf("Slack user not found (%s)", code)
	}
	return fmt.Sprintf("Slack error: %s", code)
}
