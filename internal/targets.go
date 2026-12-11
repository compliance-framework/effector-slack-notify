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
	SchemeChannel  = "slack-channel"
	SchemeUser     = "slack-user"
	SchemeEmail    = "slack-email"
	SchemeHandle   = "slack-handle"
	SchemeUsername = "slack-username"
)

// targetScheme is a scheme's manifest entry.
type targetScheme struct {
	name, pattern, description, example string
}

var targetSchemes = []targetScheme{
	{SchemeChannel, `^(#[a-z0-9._-]{1,80}|C[A-Z0-9]{8,})$`, "A Slack channel, by #name or by channel ID", "slack-channel:#platform-alerts"},
	{SchemeUser, `^[UW][A-Z0-9]{8,}$`, "A Slack member ID; the plugin sends a DM", "slack-user:U0123ABCDE"},
	{SchemeEmail, `^[^@\s]+@[^@\s]+$`, "The email of a Slack member; the plugin sends a DM", "slack-email:alice@example.com"},
	// A display name: 1-80 printable characters (what the API's identities accept: no control,
	// format or separator characters but the plain space, which can't lead or trail) and no
	// @; a leading @ is allowed and dropped before matching. \p{..} classes need JavaScript's
	// u flag.
	{SchemeHandle, `^@?[^@\p{C}\p{Z}](?:(?:[^@\p{C}\p{Z}]| ){0,78}[^@\p{C}\p{Z}])?$`, "A Slack display name (the name shown in Slack, not the username); the plugin sends a DM", "slack-handle:Alice Smith"},
	{SchemeUsername, `^[a-z0-9._-]{1,80}$`, "A Slack username (the user's name, not the display name); the plugin sends a DM", "slack-username:alice"},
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
	case SchemeHandle, SchemeUsername:
		id, err := d.userBy(ctx, userLookups[scheme], value)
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

// userLookup is how a people scheme matches a value against users.list.
type userLookup struct {
	scheme string
	field  string // what is matched, for errors: "display name", "username"
	hint   string // appended to the not-found error
	match  func(u slack.User, value string) bool
}

var userLookups = map[string]userLookup{
	SchemeHandle: {
		scheme: SchemeHandle,
		field:  "display name",
		hint:   "slack-handle matches the display name only; users without one can't be matched by handle: use slack-username:, slack-email: or slack-user:",
		match: func(u slack.User, v string) bool {
			v = strings.TrimPrefix(v, "@")
			return strings.EqualFold(u.Profile.DisplayName, v) || strings.EqualFold(u.Profile.DisplayNameNormalized, v)
		},
	},
	SchemeUsername: {
		scheme: SchemeUsername,
		field:  "username",
		hint:   "slack-username matches the Slack name, not the display name",
		match:  func(u slack.User, v string) bool { return strings.EqualFold(u.Name, v) },
	},
}

// userBy matches value in the cached users.list (shared by every people scheme), refreshing
// the cache once on a miss so a user who joined after the last load is found. No match or
// several matches is an error.
func (d *directory) userBy(ctx context.Context, l userLookup, value string) (string, error) {
	users, fresh, err := d.users.get(ctx, false)
	if err != nil {
		return "", err
	}
	id, err := matchUser(users, l, value)
	var te *targetError
	if errors.As(err, &te) && te.notFound && !fresh {
		if users, _, err = d.users.get(ctx, true); err != nil {
			return "", err
		}
		return matchUser(users, l, value)
	}
	return id, err
}

// matchUser returns the one active, human user l matches value against: deleted users, bots
// and Slackbot never match.
func matchUser(users []slack.User, l userLookup, value string) (string, error) {
	var ids []string
	for _, u := range users {
		if u.Deleted || u.IsBot || u.ID == "USLACKBOT" {
			continue
		}
		if l.match(u, value) {
			ids = append(ids, u.ID)
		}
	}
	switch len(ids) {
	case 1:
		return ids[0], nil
	case 0:
		return "", &targetError{msg: fmt.Sprintf("no Slack user with %s %q (%s)", l.field, value, l.hint), notFound: true}
	default:
		return "", &targetError{msg: fmt.Sprintf("%s:%s is ambiguous: users %s have that %s; target one of them with slack-user:<ID>", l.scheme, value, strings.Join(ids, ", "), l.field)}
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
