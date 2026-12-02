package internal

import (
	"testing"

	"github.com/compliance-framework/agent/effector"
	"github.com/compliance-framework/agent/effector/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestReconcile(t *testing.T) {
	f := newFakeSlack(t)
	p := newPlugin(t, f)
	a, b, c := subject(subjA, "A", nil), subject(subjB, "B", nil), subject(subjC, "C", nil)

	// eff1: A's message was deleted, B is no longer listed.
	eff1 := withRefs(baseEffect("slack-handle:alice", a), dmAlice, map[string]*MessageRef{
		subjA: {TS: "1.000001", State: MessageOpen},
		subjB: {TS: "1.000002", State: MessageOpen},
	})
	eff1.Generation = 3
	f.seed(dmAlice, "1.000002")
	// eff2: in sync (its message renders to the stored digest).
	eff2 := withRefs(baseEffect("slack-user:U0BOB000001", c), "D0BOB000001", map[string]*MessageRef{
		subjC: {TS: "1.000003", State: MessageOpen},
	})
	eff2.ID, eff2.Generation = "eff_other", 3
	eff2 = withRefs(eff2, "D0BOB000001", map[string]*MessageRef{subjC: {TS: "1.000003", State: MessageOpen,
		Digest: openDigest(t, eff2, c)}})
	f.seed("D0BOB000001", "1.000003")
	// eff3: inactive with an open message.
	eff3 := withRefs(baseEffect("slack-handle:alice"), dmAlice, map[string]*MessageRef{
		subjB: {TS: "1.000004", State: MessageOpen},
	})
	eff3.ID, eff3.Generation, eff3.State, eff3.Transition = "eff_inactive", 3, StateInactive, TransitionCleared
	f.seed(dmAlice, "1.000004")
	_ = b

	resp, err := p.Reconcile(ctx(t), &proto.ReconcileRequest{Effects: []*proto.EffectRequest{
		request(t, eff1, nil), request(t, eff2, nil), request(t, eff3, nil),
	}})
	require.NoError(t, err)
	byID := map[string]*proto.Result{}
	for _, o := range resp.GetOutcomes() {
		byID[o.GetEffectId()] = o.GetResult()
	}
	require.Len(t, byID, 2, "only changed effects")
	assert.NotContains(t, byID, "eff_other")

	r1 := resultRefs(t, byID["eff_7f3c"])
	assert.Equal(t, map[string]string{subjA: MessageOpen, subjB: MessageResolved}, states(r1))
	assert.NotEqual(t, "1.000001", r1.Messages[subjA].TS, "re-posted")
	assert.Equal(t, map[string]string{subjB: MessageResolved}, states(resultRefs(t, byID["eff_inactive"])))
	assert.Len(t, f.topLevelPosts(), 1, "one re-post, never a second message for a subject")

	// A second reconcile changes nothing. The cleared effect was forgotten by the plugin;
	// its document now carries the reported refs (the agent merges accepted reports).
	eff3.Applied = &Applied{Generation: eff3.Generation, Status: "applied", Refs: byID["eff_inactive"].GetRefs().AsMap()}
	assert.False(t, p.refs.has("eff_inactive"), "a cleared effect is forgotten")
	resp, err = p.Reconcile(ctx(t), &proto.ReconcileRequest{Effects: []*proto.EffectRequest{
		request(t, eff1, nil), request(t, eff2, nil), request(t, eff3, nil),
	}})
	require.NoError(t, err)
	assert.Empty(t, resp.GetOutcomes())
}

// Reconcile doesn't edit messages whose content is unchanged, and permalinks already
// known in refs aren't fetched again after a restart.
func TestReconcileLeavesUnchangedMessagesAndKnownPermalinks(t *testing.T) {
	f := newFakeSlack(t)
	a, b := subject(subjA, "A", nil), subject(subjB, "B", nil)
	res, err := newPlugin(t, f).Apply(ctx(t), request(t, baseEffect("slack-handle:alice", a, b), nil))
	require.NoError(t, err)
	require.Equal(t, 2, f.callCount("chat.getPermalink"))

	// A new process, with the API's applied refs and links.
	e := baseEffect("slack-handle:alice", a, b)
	e.Applied = &Applied{Generation: 1, Status: "applied", Refs: res.GetRefs().AsMap()}
	p := newPlugin(t, f)
	resp, err := p.Reconcile(ctx(t), &proto.ReconcileRequest{Effects: []*proto.EffectRequest{request(t, e, nil)}})
	require.NoError(t, err)
	assert.Empty(t, resp.GetOutcomes())
	assert.Empty(t, f.allUpdates(), "no edit for unchanged messages")

	// Refs without permalinks (an older plugin): fetched again, not matched to applied links
	// by title (titles aren't unique).
	refs := resultRefs(t, res)
	for _, m := range refs.Messages {
		m.Permalink = ""
	}
	e2 := withRefs(baseEffect("slack-handle:alice", a, b), dmAlice, refs.Messages)
	e2.Generation, e2.Transition = 2, TransitionRedelivered
	for _, l := range res.GetLinks() {
		e2.Applied.Links = append(e2.Applied.Links, AppliedLink{Rel: l.GetRel(), Href: l.GetHref(), Title: l.GetTitle()})
	}
	res2, err := newPlugin(t, f).Apply(ctx(t), request(t, e2, nil))
	require.NoError(t, err)
	require.Equal(t, effector.StatusApplied, res2.GetStatus(), res2.GetMessage())
	assert.Len(t, res2.GetLinks(), 2)
	assert.Equal(t, 4, f.callCount("chat.getPermalink"), "one fetch per message without a permalink")
}
