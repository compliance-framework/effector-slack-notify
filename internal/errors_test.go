package internal

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/slack-go/slack"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWithRateLimit(t *testing.T) {
	limited := &slack.RateLimitedError{RetryAfter: time.Millisecond}

	t.Run("waits out Retry-After", func(t *testing.T) {
		calls := 0
		err := withRateLimit(context.Background(), func() error {
			calls++
			if calls < 3 {
				return limited
			}
			return nil
		})
		require.NoError(t, err)
		assert.Equal(t, 3, calls)
	})
	t.Run("other errors return at once", func(t *testing.T) {
		calls := 0
		err := withRateLimit(context.Background(), func() error { calls++; return errors.New("boom") })
		assert.EqualError(t, err, "boom")
		assert.Equal(t, 1, calls)
	})
	t.Run("gives up after maxRateLimitWaits", func(t *testing.T) {
		calls := 0
		err := withRateLimit(context.Background(), func() error { calls++; return limited })
		var rl *rateLimitedError
		require.True(t, errors.As(err, &rl))
		assert.Equal(t, maxRateLimitWaits+1, calls)
	})
	t.Run("fails with the wait when it doesn't fit the deadline", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		calls := 0
		err := withRateLimit(ctx, func() error { calls++; return &slack.RateLimitedError{RetryAfter: 30 * time.Second} })
		assert.EqualError(t, err, "rate limited by Slack (ratelimited); retry after 30s")
		assert.Equal(t, 1, calls)
	})
	t.Run("a cancelled context stops waiting", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		err := withRateLimit(ctx, func() error { return &slack.RateLimitedError{RetryAfter: time.Hour} })
		var rl *rateLimitedError
		assert.True(t, errors.As(err, &rl))
	})
}

func TestSlackErrorCode(t *testing.T) {
	assert.Equal(t, "channel_not_found", slackErrorCode(slack.SlackErrorResponse{Err: "channel_not_found"}))
	assert.Equal(t, "not_in_channel", slackErrorCode(&slack.SlackErrorResponse{Err: "not_in_channel"}))
	assert.Equal(t, "is_archived", slackErrorCode(fmt.Errorf("post: %w", slack.SlackErrorResponse{Err: "is_archived"})))
	assert.Empty(t, slackErrorCode(errors.New("boom")))
}

func TestDescribeError(t *testing.T) {
	for _, tt := range []struct {
		err  error
		want string
	}{
		{&targetError{msg: "no Slack user with handle \"x\""}, "no Slack user with handle \"x\""},
		{&rateLimitedError{retryAfter: 3 * time.Second}, "rate limited by Slack (ratelimited); retry after 3s"},
		{errors.New("dial tcp: refused"), "dial tcp: refused"},
		{slack.SlackErrorResponse{Err: "channel_not_found"}, "Slack channel C0X not found (channel_not_found): check the target, or invite the bot if the channel is private"},
		{slack.SlackErrorResponse{Err: "not_in_channel"}, "the bot is not in channel C0X (not_in_channel): invite it, or grant chat:write.public for public channels"},
		{slack.SlackErrorResponse{Err: "is_archived"}, "Slack channel C0X is archived (is_archived)"},
		{slack.SlackErrorResponse{Err: "missing_scope"}, "the Slack bot token is missing a scope (missing_scope)"},
		{slack.SlackErrorResponse{Err: "missing_scope", Needed: "channels:read"}, "the Slack bot token is missing scope channels:read (missing_scope)"},
		{slack.SlackErrorResponse{Err: "token_revoked"}, "the Slack bot token was rejected (token_revoked)"},
		{slack.SlackErrorResponse{Err: "users_not_found"}, "Slack user not found (users_not_found)"},
		{slack.SlackErrorResponse{Err: "fatal_error"}, "Slack error: fatal_error"},
	} {
		assert.Equal(t, tt.want, describeError(tt.err, "C0X"))
	}
}
