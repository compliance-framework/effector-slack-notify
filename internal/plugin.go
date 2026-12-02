// Package internal implements the slack-notify effector plugin: one Slack message per
// evidence stream (subject) per effect, posted, edited, threaded and resolved as the
// effect's transitions arrive.
package internal

import (
	"context"
	"fmt"
	"sync"

	"github.com/compliance-framework/agent/effector"
	"github.com/compliance-framework/agent/effector/proto"
	"github.com/slack-go/slack"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Version is set at build time (-ldflags "-X .../internal.Version=...").
var Version = "dev"

const (
	pluginName = "slack-notify"
	effectType = "notify"
)

// Plugin is the slack-notify effector.
type Plugin struct {
	mu     sync.RWMutex
	cfg    *PluginConfig
	client *slack.Client
	dir    *directory
	helper effector.Helper
}

var _ effector.Effector = (*Plugin)(nil)

// New returns an unconfigured plugin.
func New() *Plugin {
	return &Plugin{}
}

// Describe returns the manifest: one notify capability with four target schemes.
func (p *Plugin) Describe(context.Context) (*proto.Manifest, error) {
	schemes := make([]*proto.TargetScheme, 0, len(targetSchemes))
	for _, s := range targetSchemes {
		schemes = append(schemes, &proto.TargetScheme{
			Name:         s.name,
			ValuePattern: s.pattern,
			Description:  s.description,
			Example:      s.example,
		})
	}
	return &proto.Manifest{
		Name:               pluginName,
		Version:            Version,
		PluginConfigSchema: []byte(pluginConfigSchema),
		Capabilities: []*proto.Capability{{
			Effect:             effectType,
			DefaultOnClear:     "resolve",
			RuleKinds:          []string{"state", "event"},
			TargetSchemes:      schemes,
			ActionConfigSchema: []byte(actionConfigSchema),
			ParamsSchema:       paramsSchema,
			SupportsExceptions: false,
		}},
	}, nil
}

// Configure validates the plugin config and checks the token with auth.test.
func (p *Plugin) Configure(ctx context.Context, req *proto.ConfigureRequest, helper effector.Helper) (*proto.ConfigureResponse, error) {
	cfg, err := ParsePluginConfig(req.GetConfig().AsMap())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	client := slack.New(cfg.BotToken, slack.OptionAPIURL(cfg.APIURL))
	if _, err := client.AuthTestContext(ctx); err != nil {
		switch slackErrorCode(err) {
		case "invalid_auth", "not_authed", "token_revoked", "account_inactive", "token_expired":
			return nil, status.Errorf(codes.InvalidArgument, "bot_token: rejected by Slack (%s)", slackErrorCode(err))
		}
		return nil, status.Errorf(codes.Unavailable, "slack auth.test: %v", err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cfg = cfg
	p.client = client
	p.dir = newDirectory(client, cfg.DirectoryTTL)
	p.helper = helper
	return &proto.ConfigureResponse{}, nil
}

// ValidateAction validates one action's config.
func (p *Plugin) ValidateAction(_ context.Context, req *proto.ValidateActionRequest) (*proto.ValidateActionResponse, error) {
	var errs []string
	if e := req.GetEffect(); e != "" && e != effectType {
		errs = append(errs, fmt.Sprintf("effect: %q is not supported (only %q)", e, effectType))
	}
	_, cfgErrs := ParseActionConfig(req.GetConfig().AsMap())
	errs = append(errs, cfgErrs...)
	return &proto.ValidateActionResponse{Errors: errs}, nil
}

// Apply is not implemented yet: it fails every effect.
func (p *Plugin) Apply(context.Context, *proto.EffectRequest) (*proto.Result, error) {
	return failed("apply is not implemented yet"), nil
}

// Clear is not implemented yet: it fails every effect.
func (p *Plugin) Clear(context.Context, *proto.EffectRequest) (*proto.Result, error) {
	return failed("clear is not implemented yet"), nil
}

// Reconcile is not implemented yet: it reports no outcomes.
func (p *Plugin) Reconcile(context.Context, *proto.ReconcileRequest) (*proto.ReconcileResponse, error) {
	return &proto.ReconcileResponse{}, nil
}

func failed(msg string) *proto.Result {
	return &proto.Result{Status: effector.StatusFailed, Message: msg}
}
