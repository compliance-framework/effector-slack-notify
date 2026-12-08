package internal

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	defaultDirectoryTTL = 15 * time.Minute
	defaultAPIURL       = "https://slack.com/api/"
)

// PluginConfig is plugins.<p>.config.
type PluginConfig struct {
	BotToken     string
	APIURL       string
	DirectoryTTL time.Duration
}

// ActionConfig is plugins.<p>.actions.<a>.config: operator-only settings. Wording and
// layout are rule parameters (Params), with operator defaults in the action's params.
type ActionConfig struct {
	Mention []string
}

// mentionPattern accepts user group IDs (S…) and the special mentions here, channel and
// everyone. User group handles are not accepted: messages are posted without link_names (so
// an "@channel" in evidence data stays plain text), and Slack only links a group given by ID.
var mentionPattern = regexp.MustCompile(`^(S[A-Z0-9]{6,}|@?(here|channel|everyone))$`)

// ParsePluginConfig validates the plugin config and fills in defaults.
func ParsePluginConfig(raw map[string]any) (*PluginConfig, error) {
	cfg := &PluginConfig{APIURL: defaultAPIURL, DirectoryTTL: defaultDirectoryTTL}
	var errs []string
	for _, k := range sortedKeys(raw) {
		v := raw[k]
		switch k {
		case "bot_token":
			s, ok := v.(string)
			switch {
			case !ok || strings.TrimSpace(s) == "":
				errs = append(errs, "bot_token: must be a non-empty string")
			case !strings.HasPrefix(s, "xoxb-"):
				errs = append(errs, "bot_token: must be a bot token (xoxb-…)")
			default:
				cfg.BotToken = s
			}
		case "api_url":
			s, ok := v.(string)
			if !ok || s == "" {
				errs = append(errs, "api_url: must be a non-empty string")
				continue
			}
			u, err := url.Parse(s)
			if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
				errs = append(errs, "api_url: must be an http(s) URL without credentials, query or fragment")
				continue
			}
			if u.Scheme == "http" && !isLoopback(u.Hostname()) {
				errs = append(errs, "api_url: must be https (http only for localhost, which tests use): the bot token is sent with every call")
				continue
			}
			if !strings.HasSuffix(s, "/") {
				s += "/"
			}
			cfg.APIURL = s
		case "directory_ttl":
			s, ok := v.(string)
			if !ok {
				errs = append(errs, "directory_ttl: must be a duration string such as 15m")
				continue
			}
			d, err := time.ParseDuration(s)
			if err != nil || d <= 0 {
				errs = append(errs, "directory_ttl: must be a positive duration such as 15m")
				continue
			}
			cfg.DirectoryTTL = d
		default:
			errs = append(errs, fmt.Sprintf("%s: unknown key", k))
		}
	}
	if _, ok := raw["bot_token"]; !ok {
		errs = append(errs, "bot_token: is required")
	}
	if len(errs) > 0 {
		return nil, errors.New(strings.Join(errs, "; "))
	}
	return cfg, nil
}

// ParseActionConfig validates an action config and fills in defaults. It returns every
// problem found.
func ParseActionConfig(raw map[string]any) (*ActionConfig, []string) {
	cfg := &ActionConfig{}
	var errs []string
	for _, k := range sortedKeys(raw) {
		v := raw[k]
		switch k {
		case "template":
			errs = append(errs, "template: moved to the rule parameters; set the action's params.defaults.layout (and params.locked to fix it)")
		case "mention":
			list, ok := toStringList(v)
			if !ok {
				errs = append(errs, "mention: must be a list of Slack user group IDs (S…) or here, channel, everyone")
				continue
			}
			for _, m := range list {
				if !mentionPattern.MatchString(m) {
					errs = append(errs, fmt.Sprintf("mention: %q is not a user group ID (S…) or here, channel, everyone", m))
					continue
				}
				cfg.Mention = append(cfg.Mention, strings.TrimPrefix(m, "@"))
			}
		case "title":
			errs = append(errs, "title: moved to the rule parameters; set the action's params.defaults.on.activated.title (and params.locked to fix it)")
		default:
			errs = append(errs, fmt.Sprintf("%s: unknown key", k))
		}
	}
	return cfg, errs
}

func toStringList(v any) ([]string, bool) {
	switch t := v.(type) {
	case string:
		return []string{t}, true
	case []any:
		out := make([]string, 0, len(t))
		for _, e := range t {
			s, ok := e.(string)
			if !ok {
				return nil, false
			}
			out = append(out, s)
		}
		return out, true
	case []string:
		return t, true
	}
	return nil, false
}

// isLoopback reports whether host is localhost or a loopback IP address.
func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func sortedKeys(m map[string]any) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

const pluginConfigSchema = `{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "additionalProperties": false,
  "required": ["bot_token"],
  "properties": {
    "bot_token": {"type": "string", "pattern": "^xoxb-", "description": "Slack bot token, usually ${env:SLACK_BOT_TOKEN}"},
    "api_url": {"type": "string", "format": "uri", "description": "Slack API base URL, for tests (https, or http for localhost only)"},
    "directory_ttl": {"type": "string", "default": "15m", "description": "How long the channel and user caches live"}
  }
}`

const actionConfigSchema = `{
  "$schema": "https://json-schema.org/draft/2020-12/schema",
  "type": "object",
  "additionalProperties": false,
  "properties": {
    "mention": {"type": "array", "items": {"type": "string"}, "description": "Slack user group IDs (S…), or here, channel, everyone, to mention in channel posts"}
  }
}`
