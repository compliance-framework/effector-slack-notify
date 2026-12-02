package internal

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/compliance-framework/agent/effector"
	"github.com/compliance-framework/agent/effector/proto"
	"github.com/slack-go/slack/slacktest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

func TestConfigure(t *testing.T) {
	f := newFakeSlack(t)
	tests := []struct {
		name string
		cfg  map[string]any
		want string
	}{
		{"missing token", map[string]any{"api_url": f.url()}, "bot_token: is required"},
		{"user token", map[string]any{"bot_token": "xoxp-1", "api_url": f.url()}, "bot token"},
		{"bad ttl", map[string]any{"bot_token": "xoxb-1", "api_url": f.url(), "directory_ttl": "soon"}, "directory_ttl"},
		{"bad url", map[string]any{"bot_token": "xoxb-1", "api_url": "ftp://x"}, "api_url"},
		{"http to a remote host", map[string]any{"bot_token": "xoxb-1", "api_url": "http://slack.example.com/api/"}, "api_url: must be https"},
		{"url with credentials", map[string]any{"bot_token": "xoxb-1", "api_url": "https://u:p@slack.example.com/api/"}, "without credentials"},
		{"url with query", map[string]any{"bot_token": "xoxb-1", "api_url": "https://slack.example.com/api/?x=1"}, "without credentials, query"},
		{"url with fragment", map[string]any{"bot_token": "xoxb-1", "api_url": "https://slack.example.com/api/#x"}, "or fragment"},
		{"unknown key", map[string]any{"bot_token": "xoxb-1", "api_url": f.url(), "token": "x"}, "token: unknown key"},
		{"ok", map[string]any{"bot_token": "xoxb-1", "api_url": f.url(), "directory_ttl": "5m"}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s, err := structpb.NewStruct(tt.cfg)
			require.NoError(t, err)
			_, err = New().Configure(context.Background(), &proto.ConfigureRequest{Config: s}, nil)
			if tt.want == "" {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Equal(t, codes.InvalidArgument, status.Code(err))
			assert.Contains(t, err.Error(), tt.want)
		})
	}
}

func TestConfigureRejectedToken(t *testing.T) {
	server := slacktest.NewTestServer(func(c slacktest.Customize) {
		c.Handle("/auth.test", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":false,"error":"invalid_auth"}`))
		})
	})
	server.Start()
	t.Cleanup(server.Stop)
	s, err := structpb.NewStruct(map[string]any{"bot_token": "xoxb-1", "api_url": server.GetAPIURL()})
	require.NoError(t, err)
	_, err = New().Configure(context.Background(), &proto.ConfigureRequest{Config: s}, nil)
	require.Error(t, err)
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
	assert.Contains(t, err.Error(), "bot_token: rejected by Slack (invalid_auth)")
}

func TestValidateAction(t *testing.T) {
	tests := []struct {
		name   string
		effect string
		cfg    map[string]any
		want   []string
	}{
		{"defaults", "notify", nil, nil},
		{"mentions", "notify", map[string]any{"mention": []any{"@here", "S0ABCDEF1"}}, nil},
		{"one mention", "notify", map[string]any{"mention": "here"}, nil},
		{"template moved to params", "notify", map[string]any{"template": "short"}, []string{"template: moved to the rule parameters; set the action's params.defaults.layout (and params.locked to fix it)"}},
		{"title moved to params", "notify", map[string]any{"title": "Hi"}, []string{"title: moved to the rule parameters; set the action's params.defaults.on.activated.title (and params.locked to fix it)"}},
		{"bad mention", "notify", map[string]any{"mention": []any{"Not A Handle"}}, []string{`mention: "Not A Handle" is not a user group ID (S…) or here, channel, everyone`}},
		{"group handle", "notify", map[string]any{"mention": []any{"@oncall"}}, []string{`mention: "@oncall" is not a user group ID (S…) or here, channel, everyone`}},
		{"mention not a list", "notify", map[string]any{"mention": 3.0}, []string{"mention: must be a list of Slack user group IDs (S…) or here, channel, everyone"}},
		{"unknown key", "notify", map[string]any{"channel": "#x"}, []string{"channel: unknown key"}},
		{"wrong effect", "block", nil, []string{`effect: "block" is not supported (only "notify")`}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var s *structpb.Struct
			if tt.cfg != nil {
				var err error
				s, err = structpb.NewStruct(tt.cfg)
				require.NoError(t, err)
			}
			resp, err := New().ValidateAction(context.Background(), &proto.ValidateActionRequest{Action: "a", Effect: tt.effect, Config: s})
			require.NoError(t, err)
			assert.Equal(t, tt.want, resp.GetErrors())
		})
	}
}

func TestParseActionConfigMentions(t *testing.T) {
	cfg, errs := ParseActionConfig(map[string]any{"mention": []any{"@channel", "S0ABCDEF1", "here"}})
	require.Empty(t, errs)
	assert.Equal(t, []string{"channel", "S0ABCDEF1", "here"}, cfg.Mention, "a leading @ is dropped")
}

func TestDescribe(t *testing.T) {
	m, err := New().Describe(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "slack-notify", m.GetName())
	require.Len(t, m.GetCapabilities(), 1)
	c := m.GetCapabilities()[0]
	assert.Equal(t, "notify", c.GetEffect())
	assert.Equal(t, "resolve", c.GetDefaultOnClear())
	assert.Equal(t, []string{"state", "event"}, c.GetRuleKinds())
	assert.False(t, c.GetSupportsExceptions())
	patterns := map[string]string{}
	for _, s := range c.GetTargetSchemes() {
		patterns[s.GetName()] = s.GetValuePattern()
		assert.Regexp(t, s.GetValuePattern(), strings.SplitN(s.GetExample(), ":", 2)[1], "example matches its pattern")
	}
	assert.Equal(t, map[string]string{
		SchemeChannel: `^(#[a-z0-9._-]{1,80}|C[A-Z0-9]{8,})$`,
		SchemeUser:    `^[UW][A-Z0-9]{8,}$`,
		SchemeEmail:   `^[^@\s]+@[^@\s]+$`,
		SchemeHandle:  `^[a-z0-9._-]{1,80}$`,
	}, patterns)
	assert.True(t, json.Valid(m.GetPluginConfigSchema()))
	assert.True(t, json.Valid(c.GetActionConfigSchema()))
	assert.Equal(t, paramsSchema, c.GetParamsSchema())
}

func TestNotImplementedYet(t *testing.T) {
	p := New()
	res, err := p.Apply(context.Background(), &proto.EffectRequest{})
	require.NoError(t, err)
	assert.Equal(t, effector.StatusFailed, res.GetStatus())
	res, err = p.Clear(context.Background(), &proto.EffectRequest{})
	require.NoError(t, err)
	assert.Equal(t, effector.StatusFailed, res.GetStatus())
	resp, err := p.Reconcile(context.Background(), &proto.ReconcileRequest{})
	require.NoError(t, err)
	assert.Empty(t, resp.GetOutcomes())
}
