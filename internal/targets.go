package internal

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/slack-go/slack"
)

// Target schemes.
const (
	SchemeChannel = "slack-channel"
	SchemeUser    = "slack-user"
	SchemeEmail   = "slack-email"
	SchemeHandle  = "slack-handle"
)

// targetScheme is a scheme's manifest entry.
type targetScheme struct {
	name, pattern, description, example string
}

var targetSchemes = []targetScheme{
	{SchemeChannel, `^(#[a-z0-9._-]{1,80}|C[A-Z0-9]{8,})$`, "A Slack channel, by #name or by channel ID", "slack-channel:#platform-alerts"},
	{SchemeUser, `^[UW][A-Z0-9]{8,}$`, "A Slack member ID; the plugin sends a DM", "slack-user:U0123ABCDE"},
	{SchemeEmail, `^[^@\s]+@[^@\s]+$`, "The email of a Slack member; the plugin sends a DM", "slack-email:alice@example.com"},
	{SchemeHandle, `^[a-z0-9._-]{1,80}$`, "A Slack username (name, then display name); the plugin sends a DM", "slack-handle:alice"},
}

var schemePatterns = func() map[string]*regexp.Regexp {
	m := map[string]*regexp.Regexp{}
	for _, s := range targetSchemes {
		m[s.name] = regexp.MustCompile(s.pattern)
	}
	return m
}()

// resolved is a target resolved to a Slack conversation.
type resolved struct {
	Conversation string
	// Channel is true for channel posts (mentions apply), false for DMs.
	Channel bool
}

// targetError is a target that can't be resolved; its message is shown on the effect.
type targetError struct {
	msg      string
	notFound bool
}

func (e *targetError) Error() string { return e.msg }

// directoryLoadTimeout bounds one conversations.list or users.list load. A load runs on
// its own context, not the deadline of the call that started it, so a large workspace that
// needs longer than one Apply still fills the cache for the calls after it.
const directoryLoadTimeout = 10 * time.Minute

// directory caches conversations.list and users.list for TTL, in separate caches.
type directory struct {
	client *slack.Client
	ttl    time.Duration
	now    func() time.Time

	channels *listCache[map[string]string] // name -> ID
	users    *listCache[[]slack.User]
}

func newDirectory(client *slack.Client, ttl time.Duration) *directory {
	d := &directory{client: client, ttl: ttl, now: time.Now}
	d.channels = &listCache[map[string]string]{d: d, load: d.loadChannels}
	d.users = &listCache[[]slack.User]{d: d, load: d.loadUsers}
	return d
}

// listCache is one cached listing. At most one load runs at a time and its callers share
// it; the lock is never held across a Slack call, and a caller stops waiting when its ctx
// ends while the load carries on for the next caller.
type listCache[T any] struct {
	d    *directory
	load func(context.Context) (T, error)

	mu       sync.Mutex
	val      T
	loadedAt time.Time // zero until the first successful load
	inflight *listLoad[T]
}

type listLoad[T any] struct {
	done chan struct{}
	val  T
	err  error
}

// get returns the listing, loading it when it was never loaded, has expired, or refresh is
// set. fresh is true when the value comes from a load that ran for this call.
func (c *listCache[T]) get(ctx context.Context, refresh bool) (val T, fresh bool, err error) {
	c.mu.Lock()
	if !refresh && !c.loadedAt.IsZero() && c.d.now().Sub(c.loadedAt) <= c.d.ttl {
		val = c.val
		c.mu.Unlock()
		return val, false, nil
	}
	l := c.inflight
	if l == nil {
		l = &listLoad[T]{done: make(chan struct{})}
		c.inflight = l
		go c.run(context.WithoutCancel(ctx), l)
	}
	c.mu.Unlock()
	select {
	case <-l.done:
		return l.val, true, l.err
	case <-ctx.Done():
		return val, false, fmt.Errorf("waiting for the Slack directory to load: %w", ctx.Err())
	}
}

func (c *listCache[T]) run(ctx context.Context, l *listLoad[T]) {
	ctx, cancel := context.WithTimeout(ctx, directoryLoadTimeout)
	defer cancel()
	l.val, l.err = c.load(ctx)
	c.mu.Lock()
	if l.err == nil {
		c.val, c.loadedAt = l.val, c.d.now()
	}
	c.inflight = nil
	c.mu.Unlock()
	close(l.done)
}

// splitTarget returns the scheme and value of t, from its scheme/value or its identity.
func splitTarget(t Target) (string, string) {
	if t.Scheme != "" && t.Value != "" {
		return t.Scheme, t.Value
	}
	scheme, value, _ := strings.Cut(t.Identity, ":")
	return scheme, value
}

// resolve resolves an effect's target to a conversation, opening a DM for people.
func (d *directory) resolve(ctx context.Context, t Target) (resolved, error) {
	scheme, value := splitTarget(t)
	re, ok := schemePatterns[scheme]
	if !ok {
		return resolved{}, &targetError{msg: fmt.Sprintf("unsupported target scheme %q", scheme)}
	}
	if !re.MatchString(value) {
		return resolved{}, &targetError{msg: fmt.Sprintf("target %s:%s doesn't match %s", scheme, value, re)}
	}
	switch scheme {
	case SchemeChannel:
		if !strings.HasPrefix(value, "#") {
			return resolved{Conversation: value, Channel: true}, nil
		}
		id, err := d.channelID(ctx, strings.TrimPrefix(value, "#"))
		if err != nil {
			return resolved{}, err
		}
		return resolved{Conversation: id, Channel: true}, nil
	case SchemeUser:
		return d.openDM(ctx, value)
	case SchemeEmail:
		var user *slack.User
		err := withRateLimit(ctx, func() error {
			var err error
			user, err = d.client.GetUserByEmailContext(ctx, value)
			return err
		})
		if err != nil {
			if slackErrorCode(err) == "users_not_found" {
				return resolved{}, &targetError{msg: fmt.Sprintf("no Slack user with email %s (users_not_found)", value)}
			}
			return resolved{}, err
		}
		return d.openDM(ctx, user.ID)
	case SchemeHandle:
		id, err := d.userByHandle(ctx, value)
		if err != nil {
			return resolved{}, err
		}
		return d.openDM(ctx, id)
	}
	return resolved{}, &targetError{msg: fmt.Sprintf("unsupported target scheme %q", scheme)}
}

func (d *directory) openDM(ctx context.Context, userID string) (resolved, error) {
	var ch *slack.Channel
	err := withRateLimit(ctx, func() error {
		var err error
		ch, _, _, err = d.client.OpenConversationContext(ctx, &slack.OpenConversationParameters{Users: []string{userID}})
		return err
	})
	if err != nil {
		switch slackErrorCode(err) {
		case "user_not_found", "users_not_found", "user_not_visible", "user_disabled":
			return resolved{}, &targetError{msg: fmt.Sprintf("can't open a DM with Slack user %s (%s)", userID, slackErrorCode(err))}
		}
		return resolved{}, err
	}
	return resolved{Conversation: ch.ID}, nil
}

// channelID looks a channel name up in the cached conversations.list, refreshing the cache
// once on a miss so a channel created after the last load is found.
func (d *directory) channelID(ctx context.Context, name string) (string, error) {
	channels, fresh, err := d.channels.get(ctx, false)
	if err != nil {
		return "", err
	}
	if id, ok := channels[name]; ok {
		return id, nil
	}
	if !fresh {
		if channels, _, err = d.channels.get(ctx, true); err != nil {
			return "", err
		}
		if id, ok := channels[name]; ok {
			return id, nil
		}
	}
	return "", &targetError{msg: fmt.Sprintf("Slack channel #%s not found (channel_not_found): check the name, or invite the bot if it is private", name)}
}

func (d *directory) loadChannels(ctx context.Context) (map[string]string, error) {
	channels := map[string]string{}
	params := &slack.GetConversationsParameters{
		Types:           []string{"public_channel", "private_channel"},
		ExcludeArchived: true,
		Limit:           1000,
	}
	for {
		var page []slack.Channel
		var next string
		err := withRateLimit(ctx, func() error {
			var err error
			page, next, err = d.client.GetConversationsContext(ctx, params)
			return err
		})
		if err != nil {
			return nil, fmt.Errorf("list Slack channels: %w", err)
		}
		for _, c := range page {
			channels[c.Name] = c.ID
		}
		if next == "" {
			return channels, nil
		}
		params.Cursor = next
	}
}

// userByHandle matches handle against users' name, then profile.display_name, in the
// cached users.list. No match or several matches is an error.
func (d *directory) userByHandle(ctx context.Context, handle string) (string, error) {
	users, fresh, err := d.users.get(ctx, false)
	if err != nil {
		return "", err
	}
	id, err := matchHandle(users, handle)
	var te *targetError
	if errors.As(err, &te) && te.notFound && !fresh {
		if users, _, err = d.users.get(ctx, true); err != nil {
			return "", err
		}
		return matchHandle(users, handle)
	}
	return id, err
}

func matchHandle(users []slack.User, handle string) (string, error) {
	match := func(f func(u slack.User) bool) []slack.User {
		var out []slack.User
		for _, u := range users {
			if u.Deleted || u.IsBot || u.ID == "USLACKBOT" {
				continue
			}
			if f(u) {
				out = append(out, u)
			}
		}
		return out
	}
	byName := match(func(u slack.User) bool { return strings.EqualFold(u.Name, handle) })
	if len(byName) == 1 {
		return byName[0].ID, nil
	}
	if len(byName) > 1 {
		return "", &targetError{msg: fmt.Sprintf("Slack handle %q is ambiguous: %d users have that name", handle, len(byName))}
	}
	byDisplay := match(func(u slack.User) bool { return strings.EqualFold(u.Profile.DisplayName, handle) })
	switch len(byDisplay) {
	case 1:
		return byDisplay[0].ID, nil
	case 0:
		return "", &targetError{msg: fmt.Sprintf("no Slack user with handle %q (matched against name and display name)", handle), notFound: true}
	default:
		ids := make([]string, 0, len(byDisplay))
		for _, u := range byDisplay {
			ids = append(ids, u.ID)
		}
		return "", &targetError{msg: fmt.Sprintf("Slack handle %q is ambiguous: display name of %s; use slack-user:<ID>", handle, strings.Join(ids, ", "))}
	}
}

func (d *directory) loadUsers(ctx context.Context) ([]slack.User, error) {
	// GetUsersContext pages through users.list and waits out rate limits itself, bounded by ctx.
	users, err := d.client.GetUsersContext(ctx, slack.GetUsersOptionLimit(200))
	if err != nil {
		return nil, fmt.Errorf("list Slack users: %w", err)
	}
	return users, nil
}
