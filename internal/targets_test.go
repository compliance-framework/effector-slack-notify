package internal

import (
	"context"
	"errors"
	"strings"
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
		// slack-handle matches the display name only, case-insensitively, with an optional @.
		{"slack-handle:Alice", resolved{Conversation: dmAlice}, ""},
		{"slack-handle:alice", resolved{Conversation: dmAlice}, ""},
		{"slack-handle:ALICE", resolved{Conversation: dmAlice}, ""},
		{"slack-handle:@Alice", resolved{Conversation: dmAlice}, ""},
		{"slack-handle:Dave", resolved{Conversation: "D0DAVE00001"}, ""},
		{"slack-handle:Grace Hopper", resolved{Conversation: "D0GRACE0001"}, ""},
		{"slack-handle:grace hopper", resolved{Conversation: "D0GRACE0001"}, ""},
		{"slack-handle:José", resolved{Conversation: "D0JOSE00001"}, ""},
		{"slack-handle:Zoë 🚀", resolved{Conversation: "D0ZOE000001"}, ""},
		{"slack-handle:Alice Smith (she/her)", resolved{Conversation: "D0ASMITH001"}, ""},
		{"slack-handle:dave.smith", resolved{}, `no Slack user with display name "dave.smith" (slack-handle matches the display name only; users without one can't be matched by handle: use slack-username:, slack-email: or slack-user:)`},
		{"slack-handle:frank", resolved{}, `no Slack user with display name "frank"`}, // a name, and no display name
		{"slack-handle:gus", resolved{}, "slack-handle:gus is ambiguous: users U0BOB000001, U0GUS000001 have that display name; target one of them with slack-user:<ID>"},
		{"slack-handle:carol", resolved{}, `no Slack user with display name "carol"`},           // deleted users don't match
		{"slack-handle:Deploy Bot", resolved{}, `no Slack user with display name "Deploy Bot"`}, // bots don't match
		{"slack-handle: Alice", resolved{}, "doesn't match"},
		{"slack-handle:Alice ", resolved{}, "doesn't match"},
		{"slack-handle:a@b", resolved{}, "doesn't match"},
		{"slack-handle:@", resolved{}, "doesn't match"},
		{"slack-handle:@@Alice", resolved{}, "doesn't match"},
		{"slack-handle:Alice\nSmith", resolved{}, "doesn't match"},
		{"slack-handle:Alice\u00a0Smith", resolved{}, "doesn't match"}, // NBSP: only the plain space is printable
		{"slack-handle:\u00a0Alice", resolved{}, "doesn't match"},
		{"slack-handle:Alice\u00a0", resolved{}, "doesn't match"},
		{"slack-handle:Alice\x7f", resolved{}, "doesn't match"},                                    // DEL
		{"slack-handle:Alice\u0085Smith", resolved{}, "doesn't match"},                             // a C1 control
		{"slack-handle:Alice\u200bSmith", resolved{}, "doesn't match"},                             // a format character (zero-width space)
		{"slack-handle:" + strings.Repeat("a", 80), resolved{}, "no Slack user with display name"}, // 80 characters pass the pattern
		{"slack-handle:" + strings.Repeat("é", 80), resolved{}, "no Slack user with display name"},
		{"slack-handle:" + strings.Repeat("a", 81), resolved{}, "doesn't match"},
		// slack-username matches the Slack name only.
		{"slack-username:alice", resolved{Conversation: dmAlice}, ""},
		{"slack-username:dave.smith", resolved{Conversation: "D0DAVE00001"}, ""},
		{"slack-username:frank", resolved{Conversation: "D0FRANK0001"}, ""},
		{"slack-username:dave", resolved{}, `no Slack user with username "dave" (slack-username matches the Slack name, not the display name)`},
		{"slack-username:gus", resolved{}, `no Slack user with username "gus"`},
		{"slack-username:carol", resolved{}, `no Slack user with username "carol"`},         // deleted users don't match
		{"slack-username:deploybot", resolved{}, `no Slack user with username "deploybot"`}, // bots don't match
		{"slack-username:ALICE", resolved{}, "doesn't match"},
		{"slack-username:Grace Hopper", resolved{}, "doesn't match"},
		{"slack-username:@alice", resolved{}, "doesn't match"},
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

func TestMatchUserAmbiguous(t *testing.T) {
	users := []slack.User{
		{ID: "U1", Name: "sam", Profile: slack.UserProfile{DisplayName: "Sam"}},
		{ID: "U2", Name: "Sam", Profile: slack.UserProfile{DisplayName: "sam"}},
		{ID: "U3", Name: "sam", IsBot: true, Profile: slack.UserProfile{DisplayName: "Sam"}},
		{ID: "USLACKBOT", Name: "sam", Profile: slack.UserProfile{DisplayName: "Sam"}},
	}
	_, err := matchUser(users, userLookups[SchemeUsername], "sam")
	require.Error(t, err)
	assert.Equal(t, "slack-username:sam is ambiguous: users U1, U2 have that username; target one of them with slack-user:<ID>", err.Error())
	_, err = matchUser(users, userLookups[SchemeHandle], "@SAM")
	require.Error(t, err)
	assert.Equal(t, "slack-handle:@SAM is ambiguous: users U1, U2 have that display name; target one of them with slack-user:<ID>", err.Error())
}

func TestMatchUserDisplayNameNormalized(t *testing.T) {
	users := []slack.User{
		{ID: "U1", Name: "zoe", Profile: slack.UserProfile{DisplayName: "Zoë 🚀", DisplayNameNormalized: "Zoe"}},
		{ID: "U2", Name: "zed", Profile: slack.UserProfile{DisplayName: "Zed"}},
	}
	for _, v := range []string{"Zoë 🚀", "zoe", "@Zoe"} {
		id, err := matchUser(users, userLookups[SchemeHandle], v)
		require.NoError(t, err, v)
		assert.Equal(t, "U1", id, v)
	}
	_, err := matchUser(users, userLookups[SchemeUsername], "Zoe")
	require.NoError(t, err, "usernames match case-insensitively")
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

	// Handles and usernames: one users.list shared by both, reloaded once on a miss.
	resolve("slack-handle:Alice")
	resolve("slack-username:dave.smith")
	assert.Equal(t, 1, f.callCount("users.list"), "both schemes share the cached users.list")
	f.mu.Lock()
	f.addUser("U0ERIN00001", "erin", "")
	f.mu.Unlock()
	resolve("slack-username:erin")
	assert.Equal(t, 2, f.callCount("users.list"), "a user who joined after the load is found")
	f.mu.Lock()
	f.addUser("U0FAY000001", "fay", "Fay Wray")
	f.mu.Unlock()
	resolve("slack-handle:Fay Wray")
	assert.Equal(t, 3, f.callCount("users.list"), "a display name set after the load is found")
	_, err := d.resolve(context.Background(), target("slack-handle:nobody"))
	require.Error(t, err)
	assert.Equal(t, 4, f.callCount("users.list"), "a handle miss on a cache loaded earlier refreshes once")
	_, err = d.resolve(context.Background(), target("slack-username:nobody"))
	require.Error(t, err)
	assert.Equal(t, 5, f.callCount("users.list"), "a username miss on a cache loaded earlier refreshes once")
	_, err = d.resolve(context.Background(), target("slack-handle:gus"))
	require.Error(t, err)
	assert.Equal(t, 5, f.callCount("users.list"), "an ambiguous match doesn't refresh")

	// Expired caches are reloaded.
	d.now = func() time.Time { return time.Now().Add(time.Hour) }
	resolve("slack-handle:alice")
	resolve("slack-channel:#payments")
	assert.Equal(t, 6, f.callCount("users.list"))
	assert.Equal(t, 3, f.callCount("conversations.list"))

	// IDs need no lookups; people get a DM opened.
	resolve("slack-channel:C0PAYMENTS1")
	assert.Equal(t, 3, f.callCount("conversations.list"))
	assert.Equal(t, 5, f.callCount("conversations.open"), "alice, dave, erin, fay, alice again")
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
