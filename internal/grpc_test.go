package internal

import (
	"context"
	"testing"
	"time"

	"github.com/compliance-framework/agent/effector"
	"github.com/compliance-framework/agent/effector/proto"
	"github.com/hashicorp/go-plugin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

// nopHelper is the agent side of EffectorHelper; the plugin doesn't call it in phase 1.
type nopHelper struct{}

func (nopHelper) ListEffects(context.Context, *proto.ListEffectsRequest) (*proto.ListEffectsResponse, error) {
	return &proto.ListEffectsResponse{}, nil
}

func (nopHelper) ReportStatus(context.Context, *proto.ReportStatusRequest) (*proto.ReportStatusResponse, error) {
	return &proto.ReportStatusResponse{}, nil
}

func (nopHelper) Observe(context.Context, *proto.ObserveRequest) (*proto.ObserveResponse, error) {
	return nil, status.Error(codes.Unimplemented, "not in phase 1")
}

func (nopHelper) GetContext(context.Context, *proto.GetContextRequest) (*proto.GetContextResponse, error) {
	return nil, status.Error(codes.Unimplemented, "not in phase 1")
}

// TestGRPCRoundTrip drives the plugin through the agent's go-plugin client, as the agent does.
func TestGRPCRoundTrip(t *testing.T) {
	c, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	f := newFakeSlack(t)

	client, _ := plugin.TestPluginGRPCConn(t, false, map[string]plugin.Plugin{
		effector.PluginName: &effector.EffectorGRPCPlugin{Impl: New()},
	})
	t.Cleanup(func() { _ = client.Close() })
	raw, err := client.Dispense(effector.PluginName)
	require.NoError(t, err)
	agent := raw.(*effector.GRPCClient)

	m, err := agent.Describe(c)
	require.NoError(t, err)
	assert.Equal(t, "slack-notify", m.GetName())
	assert.Equal(t, paramsSchema, m.GetCapabilities()[0].GetParamsSchema())

	cfg, err := structpb.NewStruct(map[string]any{"bot_token": "xoxb-test", "api_url": f.url()})
	require.NoError(t, err)
	_, err = agent.Configure(c, &proto.ConfigureRequest{Config: cfg}, nopHelper{})
	require.NoError(t, err)

	v, err := agent.ValidateAction(c, &proto.ValidateActionRequest{Action: "notify-owner", Effect: "notify"})
	require.NoError(t, err)
	assert.Empty(t, v.GetErrors())

	req := withParams(t, request(t, baseEffect("slack-handle:alice", subject(subjA, "A", nil)), nil), map[string]any{"layout": "short", "on": map[string]any{"activated": map[string]any{"style": "warning"}}})
	res, err := agent.Apply(c, req)
	require.NoError(t, err)
	assert.Equal(t, effector.StatusApplied, res.GetStatus(), res.GetMessage())
	assert.Equal(t, dmAlice, res.GetRefs().AsMap()["conversation"])
	require.Len(t, f.topLevelPosts(), 1)
	assert.Contains(t, f.topLevelPosts()[0].Blocks, ":large_yellow_circle: *Evidence must pass*", "params reach the plugin")
}
