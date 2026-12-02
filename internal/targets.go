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

// directory caches conversations.list and users.list for TTL.
type directory struct {
	client *slack.Client
	ttl    time.Duration
	now    func() time.Time

	mu         sync.Mutex
	channels   map[string]string // name -> ID
	channelsAt time.Time
	users      []slack.User
	usersAt    time.Time
}

func newDirectory(client *slack.Client, ttl time.Duration) *directory {
	return &directory{client: client, ttl: ttl, now: time.Now}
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
	d.mu.Lock()
	defer d.mu.Unlock()
	fresh := false
	if d.channels == nil || d.now().Sub(d.channelsAt) > d.ttl {
		if err := d.loadChannelsLocked(ctx); err != nil {
			return "", err
		}
		fresh = true
	}
	if id, ok := d.channels[name]; ok {
		return id, nil
	}
	if !fresh {
		if err := d.loadChannelsLocked(ctx); err != nil {
			return "", err
		}
		if id, ok := d.channels[name]; ok {
			return id, nil
		}
	}
	return "", &targetError{msg: fmt.Sprintf("Slack channel #%s not found (channel_not_found): check the name, or invite the bot if it is private", name)}
}

func (d *directory) loadChannelsLocked(ctx context.Context) error {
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
			return fmt.Errorf("list Slack channels: %w", err)
		}
		for _, c := range page {
			channels[c.Name] = c.ID
		}
		if next == "" {
			break
		}
		params.Cursor = next
	}
	d.channels = channels
	d.channelsAt = d.now()
	return nil
}

// userByHandle matches handle against users' name, then profile.display_name, in the
// cached users.list. No match or several matches is an error.
func (d *directory) userByHandle(ctx context.Context, handle string) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	fresh := false
	if d.users == nil || d.now().Sub(d.usersAt) > d.ttl {
		if err := d.loadUsersLocked(ctx); err != nil {
			return "", err
		}
		fresh = true
	}
	id, err := matchHandle(d.users, handle)
	var te *targetError
	if errors.As(err, &te) && te.notFound && !fresh {
		if err := d.loadUsersLocked(ctx); err != nil {
			return "", err
		}
		return matchHandle(d.users, handle)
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

func (d *directory) loadUsersLocked(ctx context.Context) error {
	// GetUsersContext pages through users.list and waits out rate limits itself, bounded by ctx.
	users, err := d.client.GetUsersContext(ctx, slack.GetUsersOptionLimit(200))
	if err != nil {
		return fmt.Errorf("list Slack users: %w", err)
	}
	d.users = users
	d.usersAt = d.now()
	return nil
}
