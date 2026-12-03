package internal

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/slack-go/slack"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestDirectory(t *testing.T, f *fakeSlack) *directory {
	t.Helper()
	return newDirectory(slack.New("xoxb-test", slack.OptionAPIURL(f.url())), time.Minute)
}

func target(identity string) Target {
	return baseEffect(identity).Target
}

func TestResolve(t *testing.T) {
	tests := []struct {
		target  string
		want    resolved
		wantErr string
	}{
		{"slack-channel:#platform-alerts", resolved{Conversation: "C0PLATFORM1", Channel: true}, ""},
		{"slack-channel:C0PAYMENTS1", resolved{Conversation: "C0PAYMENTS1", Channel: true}, ""},
		{"slack-user:U0ALICE0001", resolved{Conversation: dmAlice}, ""},
		{"slack-email:alice@example.com", resolved{Conversation: dmAlice}, ""},
		{"slack-handle:alice", resolved{Conversation: dmAlice}, ""},
		{"slack-handle:ALICE", resolved{}, "doesn't match"},
		{"slack-handle:dave.smith", resolved{Conversation: "D0DAVE00001"}, ""},
		// Display names don't match: "Dave" is dave.smith's, "gus" is shared by two users.
		{"slack-handle:dave", resolved{}, `no Slack user with handle "dave" (matched against the Slack name, not the display name)`},
		{"slack-handle:gus", resolved{}, `no Slack user with handle "gus"`},
		{"slack-handle:nobody", resolved{}, `no Slack user with handle "nobody" (matched against the Slack name, not the display name)`},
		{"slack-handle:carol", resolved{}, `no Slack user with handle "carol"`}, // deleted users don't match
		{"slack-channel:#nope", resolved{}, "Slack channel #nope not found (channel_not_found)"},
		{"slack-email:nobody@example.com", resolved{}, "no Slack user with email nobody@example.com (users_not_found)"},
		{"slack-channel:platform-alerts", resolved{}, "doesn't match"},
		{"slack-team:T0123", resolved{}, `unsupported target scheme "slack-team"`},
	}
	for _, tt := range tests {
		t.Run(tt.target, func(t *testing.T) {
			got, err := newTestDirectory(t, newFakeSlack(t)).resolve(context.Background(), target(tt.target))
			if tt.wantErr != "" {
				require.Error(t, err)
				var te *targetError
				assert.True(t, errors.As(err, &te), "a target error, shown on the effect")
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestResolveFromIdentityOnly(t *testing.T) {
	got, err := newTestDirectory(t, newFakeSlack(t)).resolve(context.Background(), Target{Identity: "slack-handle:alice"})
	require.NoError(t, err)
	assert.Equal(t, resolved{Conversation: dmAlice}, got)
}

func TestMatchHandleAmbiguousName(t *testing.T) {
	users := []slack.User{{ID: "U1", Name: "sam"}, {ID: "U2", Name: "Sam"}, {ID: "U3", Name: "sam", IsBot: true}}
	_, err := matchHandle(users, "sam")
	require.Error(t, err)
	assert.Equal(t, `Slack handle "sam" is ambiguous: 2 users have that name`, err.Error())
}

func TestOpenDMUnknownUser(t *testing.T) {
	_, err := newTestDirectory(t, newFakeSlack(t)).openDM(context.Background(), "X0NOBODY01")
	var te *targetError
	require.True(t, errors.As(err, &te))
	assert.Equal(t, "can't open a DM with Slack user X0NOBODY01 (user_not_found)", err.Error())
}

func TestDirectoryCaches(t *testing.T) {
	f := newFakeSlack(t)
	d := newTestDirectory(t, f)
	resolve := func(identity string) {
		t.Helper()
		_, err := d.resolve(context.Background(), target(identity))
		require.NoError(t, err)
	}

	// Channel names: one conversations.list, reloaded once on a miss.
	resolve("slack-channel:#platform-alerts")
	resolve("slack-channel:#payments")
	assert.Equal(t, 1, f.callCount("conversations.list"))
	f.mu.Lock()
	f.channels["new-channel"] = "C0NEWCHAN01"
	f.mu.Unlock()
	resolve("slack-channel:#new-channel")
	assert.Equal(t, 2, f.callCount("conversations.list"), "a channel created after the load is found")

	// Handles: one users.list, reloaded once on a miss.
	resolve("slack-handle:alice")
	resolve("slack-handle:dave.smith")
	assert.Equal(t, 1, f.callCount("users.list"))
	f.mu.Lock()
	f.addUser("U0ERIN00001", "erin", "")
	f.mu.Unlock()
	resolve("slack-handle:erin")
	assert.Equal(t, 2, f.callCount("users.list"), "a user who joined after the load is found")
	_, err := d.resolve(context.Background(), target("slack-handle:nobody"))
	require.Error(t, err)
	assert.Equal(t, 3, f.callCount("users.list"), "a miss on a cache loaded earlier refreshes once")

	// Expired caches are reloaded.
	d.now = func() time.Time { return time.Now().Add(time.Hour) }
	resolve("slack-handle:alice")
	resolve("slack-channel:#payments")
	assert.Equal(t, 4, f.callCount("users.list"))
	assert.Equal(t, 3, f.callCount("conversations.list"))

	// IDs need no lookups; people get a DM opened.
	resolve("slack-channel:C0PAYMENTS1")
	assert.Equal(t, 3, f.callCount("conversations.list"))
	assert.Equal(t, 4, f.callCount("conversations.open"), "alice, dave, erin, alice again")
}

func TestDirectoryWaitsOutRateLimits(t *testing.T) {
	f := newFakeSlack(t)
	f.rateLimit["conversations.list"] = 1
	got, err := newTestDirectory(t, f).resolve(context.Background(), target("slack-channel:#payments"))
	require.NoError(t, err)
	assert.Equal(t, "C0PAYMENTS1", got.Conversation)
	assert.Equal(t, 2, f.callCount("conversations.list"))
}

func TestDirectoryPagesChannels(t *testing.T) {
	f := newFakeSlack(t)
	f.channels["zz-last"] = "C0ZZLAST001"
	f.pageSize = 1
	got, err := newTestDirectory(t, f).resolve(context.Background(), target("slack-channel:#zz-last"))
	require.NoError(t, err)
	assert.Equal(t, "C0ZZLAST001", got.Conversation, "a channel on the last page resolves")
	assert.Equal(t, []string{"", "1", "2"}, f.cursors, "each next_cursor is sent back")
}

func TestDirectoryLoadOutlivesTheCall(t *testing.T) {
	f := newFakeSlack(t)
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	t.Cleanup(unblock) // before the fake server stops
	f.block["users.list"] = release
	d := newTestDirectory(t, f)

	// A slow users.list: the call gives up at its own deadline...
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := d.resolve(ctx, target("slack-handle:alice"))
	require.ErrorIs(t, err, context.DeadlineExceeded)

	// ...channels don't wait for users...
	got, err := d.resolve(context.Background(), target("slack-channel:#payments"))
	require.NoError(t, err)
	assert.Equal(t, "C0PAYMENTS1", got.Conversation)

	// ...and the load carries on, filling the cache for the next call.
	unblock()
	got, err = d.resolve(context.Background(), target("slack-handle:alice"))
	require.NoError(t, err)
	assert.Equal(t, dmAlice, got.Conversation)
	assert.Equal(t, 1, f.callCount("users.list"), "the load the first call gave up on filled the cache")
}
