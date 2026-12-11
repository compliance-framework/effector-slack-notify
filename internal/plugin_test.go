package internal

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/compliance-framework/agent/effector"
	"github.com/compliance-framework/agent/effector/proto"
	"github.com/slack-go/slack/slacktest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/structpb"
)

func newPlugin(t *testing.T, f *fakeSlack) *Plugin {
	t.Helper()
	p := New()
	cfg, err := structpb.NewStruct(map[string]any{"bot_token": "xoxb-test", "api_url": f.url()})
	require.NoError(t, err)
	_, err = p.Configure(context.Background(), &proto.ConfigureRequest{Config: cfg}, nil)
	require.NoError(t, err)
	return p
}

func request(t *testing.T, eff *Effect, actionCfg map[string]any) *proto.EffectRequest {
	t.Helper()
	doc, err := json.Marshal(eff)
	require.NoError(t, err)
	var cfg *structpb.Struct
	if actionCfg != nil {
		cfg, err = structpb.NewStruct(actionCfg)
		require.NoError(t, err)
	}
	return &proto.EffectRequest{Action: eff.Action.EffectorAction, ActionConfig: cfg, EffectDocument: doc}
}

// openDigest is the digest of s's open message rendered with the default params.
func openDigest(t *testing.T, e *Effect, s Subject) string {
	t.Helper()
	rd, err := newRenderer(DefaultParams(), &ActionConfig{}, false)
	require.NoError(t, err)
	m, err := rd.open(e, s)
	require.NoError(t, err)
	return m.digest()
}

func ctx(t *testing.T) context.Context {
	c, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	return c
}

func resultRefs(t *testing.T, res *proto.Result) *Refs {
	t.Helper()
	require.NotNil(t, res.GetRefs(), "result has refs")
	return decodeRefs(res.GetRefs().AsMap())
}

func texts(ms []*fakeMessage) []string {
	var out []string
	for _, m := range ms {
		out = append(out, m.Text)
	}
	return out
}

// TestTransitions runs each transition against a fake Slack, starting from refs the API
// sends back (applied.refs) and messages that already exist.
func TestTransitions(t *testing.T) {
	a := subject(subjA, "Branch protection on main", map[string]string{"owner": "alice", "_agent": "x"})
	b := subject(subjB, "Signed commits", map[string]string{"owner": "alice"})
	c := subject(subjC, "Secret scanning", map[string]string{"owner": "alice"})

	openAB := map[string]*MessageRef{
		subjA: {TS: "1.000001", State: MessageOpen, Title: a.Title, URL: a.URL},
		subjB: {TS: "1.000002", State: MessageOpen, Title: b.Title, URL: b.URL},
	}
	cloneMsgs := func(in map[string]*MessageRef) map[string]*MessageRef {
		out := map[string]*MessageRef{}
		for k, v := range in {
			c := *v
			out[k] = &c
		}
		return out
	}

	tests := []struct {
		name  string
		clear bool
		// effect builds the effect; seeded is the messages that exist in Slack (ts in dmAlice).
		effect  func() *Effect
		seeded  []string
		deleted []string

		wantStatus  string
		wantMessage string
		wantPosts   int
		wantUpdates int
		wantReplies []string
		wantStates  map[string]string
		wantUpdated string // substring every update's text must contain
	}{
		{
			name:        "activated posts one message per subject",
			effect:      func() *Effect { return baseEffect("slack-handle:alice", a, b) },
			wantStatus:  effector.StatusApplied,
			wantPosts:   2,
			wantStates:  map[string]string{subjA: MessageOpen, subjB: MessageOpen},
			wantReplies: nil,
		},
		{
			name: "activated edits existing messages and posts missing ones",
			effect: func() *Effect {
				e := baseEffect("slack-handle:alice", a, b, c)
				e.Generation = 5
				return withRefs(e, dmAlice, cloneMsgs(openAB))
			},
			seeded:      []string{"1.000001", "1.000002"},
			wantStatus:  effector.StatusApplied,
			wantPosts:   1,
			wantUpdates: 2,
			wantStates:  map[string]string{subjA: MessageOpen, subjB: MessageOpen, subjC: MessageOpen},
		},
		{
			name: "redelivered edits every open message again",
			effect: func() *Effect {
				e := baseEffect("slack-handle:alice", a, b)
				e.Generation, e.Transition = 5, TransitionRedelivered
				return withRefs(e, dmAlice, cloneMsgs(openAB))
			},
			seeded:      []string{"1.000001", "1.000002"},
			wantStatus:  effector.StatusApplied,
			wantUpdates: 2,
			wantStates:  map[string]string{subjA: MessageOpen, subjB: MessageOpen},
		},
		{
			name: "activated re-posts a deleted message",
			effect: func() *Effect {
				e := baseEffect("slack-handle:alice", a, b)
				e.Generation = 5
				return withRefs(e, dmAlice, cloneMsgs(openAB))
			},
			seeded:      []string{"1.000002"}, // A's message was deleted
			wantStatus:  effector.StatusApplied,
			wantPosts:   1,
			wantUpdates: 1,
			wantStates:  map[string]string{subjA: MessageOpen, subjB: MessageOpen},
		},
		{
			name: "updated posts entered, resolves left with a reply, leaves unchanged alone",
			effect: func() *Effect {
				e := baseEffect("slack-handle:alice", b, c)
				e.Generation, e.Transition = 5, TransitionUpdated
				e.Trigger.Changes = Changes{Entered: []string{subjC}, Left: []string{subjA}}
				msgs := cloneMsgs(openAB)
				// B's digest is what this plugin renders for it, so it isn't edited.
				msgs[subjB].Digest = openDigest(t, e, b)
				return withRefs(e, dmAlice, msgs)
			},
			seeded:      []string{"1.000001", "1.000002"},
			wantStatus:  effector.StatusApplied,
			wantPosts:   1,
			wantUpdates: 1,
			wantReplies: []string{"No longer matching."},
			wantStates:  map[string]string{subjA: MessageResolved, subjB: MessageOpen, subjC: MessageOpen},
			wantUpdated: "No longer matching",
		},
		{
			name: "updated edits a subject whose document changed",
			effect: func() *Effect {
				e := baseEffect("slack-handle:alice", a, b)
				e.Generation, e.Transition = 5, TransitionUpdated
				msgs := cloneMsgs(openAB)
				msgs[subjB].Digest = openDigest(t, e, b)
				msgs[subjA].Digest = "stale"
				return withRefs(e, dmAlice, msgs)
			},
			seeded:      []string{"1.000001", "1.000002"},
			wantStatus:  effector.StatusApplied,
			wantUpdates: 1,
			wantStates:  map[string]string{subjA: MessageOpen, subjB: MessageOpen},
		},
		{
			name: "repeated replies in each open thread with n of max",
			effect: func() *Effect {
				e := baseEffect("slack-handle:alice", a, b)
				e.Generation, e.Transition, e.RepeatCount, e.MaxRepeats = 5, TransitionRepeated, 2, 3
				msgs := cloneMsgs(openAB)
				for _, s := range []Subject{a, b} {
					msgs[s.ID].Digest = openDigest(t, e, s)
				}
				return withRefs(e, dmAlice, msgs)
			},
			seeded:      []string{"1.000001", "1.000002"},
			wantStatus:  effector.StatusApplied,
			wantReplies: []string{"Reminder 2 of 3: still matching.", "Reminder 2 of 3: still matching."},
			wantStates:  map[string]string{subjA: MessageOpen, subjB: MessageOpen},
		},
		{
			name: "repeated doesn't reply twice for the same generation",
			effect: func() *Effect {
				e := baseEffect("slack-handle:alice", a, b)
				e.Generation, e.Transition, e.RepeatCount = 5, TransitionRepeated, 2
				msgs := cloneMsgs(openAB)
				for _, s := range []Subject{a, b} {
					msgs[s.ID].Digest = openDigest(t, e, s)
					msgs[s.ID].ReplyGeneration = 5
				}
				return withRefs(e, dmAlice, msgs)
			},
			seeded:     []string{"1.000001", "1.000002"},
			wantStatus: effector.StatusApplied,
			wantStates: map[string]string{subjA: MessageOpen, subjB: MessageOpen},
		},
		{
			name: "finished replies the last repeat, no more reminders, in each open thread",
			effect: func() *Effect {
				e := baseEffect("slack-handle:alice", a, b)
				e.Generation, e.Transition, e.State, e.RepeatCount = 5, TransitionFinished, StateFinished, 3
				e.Action.MaxRepeats = 3
				msgs := map[string]*MessageRef{subjA: {TS: "1.000001", State: MessageOpen}, subjB: {TS: "1.000002", State: MessageOpen}}
				return withRefs(e, dmAlice, msgs)
			},
			seeded:      []string{"1.000001", "1.000002"},
			wantStatus:  effector.StatusApplied,
			wantUpdates: 2,
			wantReplies: []string{
				"Reminder 3 of 3. No more reminders.",
				"Reminder 3 of 3. No more reminders.",
			},
			wantStates: map[string]string{subjA: MessageOpen, subjB: MessageOpen},
		},
		{
			name:  "cleared resolves every open message and replies",
			clear: true,
			effect: func() *Effect {
				e := baseEffect("slack-handle:alice")
				e.Generation, e.Transition, e.State = 5, TransitionCleared, StateInactive
				e.Trigger.Changes = Changes{Left: []string{subjA, subjB}}
				return withRefs(e, dmAlice, cloneMsgs(openAB))
			},
			seeded:      []string{"1.000001", "1.000002"},
			wantStatus:  effector.StatusApplied,
			wantUpdates: 2,
			wantReplies: []string{"No longer matching.", "No longer matching."},
			wantStates:  map[string]string{subjA: MessageResolved, subjB: MessageResolved},
			wantUpdated: "No longer matching",
		},
		{
			name:  "disabled says why",
			clear: true,
			effect: func() *Effect {
				e := baseEffect("slack-handle:alice")
				e.Generation, e.Transition, e.State = 5, TransitionDisabled, StateInactive
				return withRefs(e, dmAlice, cloneMsgs(openAB))
			},
			seeded:      []string{"1.000001", "1.000002"},
			wantStatus:  effector.StatusApplied,
			wantUpdates: 2,
			wantReplies: []string{"No longer matching.", "No longer matching."},
			wantStates:  map[string]string{subjA: MessageResolved, subjB: MessageResolved},
			wantUpdated: "the rule was disabled",
		},
		{
			name:  "removed says why",
			clear: true,
			effect: func() *Effect {
				e := baseEffect("slack-handle:alice")
				e.Generation, e.Transition, e.State = 5, TransitionRemoved, StateInactive
				return withRefs(e, dmAlice, map[string]*MessageRef{subjA: {TS: "1.000001", State: MessageOpen, Title: a.Title}})
			},
			seeded:      []string{"1.000001"},
			wantStatus:  effector.StatusApplied,
			wantUpdates: 1,
			wantReplies: []string{"No longer matching."},
			wantStates:  map[string]string{subjA: MessageResolved},
			wantUpdated: "the rule action was removed",
		},
		{
			name:  "clear of a deleted message only marks it resolved",
			clear: true,
			effect: func() *Effect {
				e := baseEffect("slack-handle:alice")
				e.Generation, e.Transition, e.State = 5, TransitionCleared, StateInactive
				return withRefs(e, dmAlice, map[string]*MessageRef{subjA: {TS: "1.000001", State: MessageOpen}})
			},
			wantStatus: effector.StatusApplied,
			wantStates: map[string]string{subjA: MessageResolved},
		},
		{
			name: "occurred posts one message for the event",
			effect: func() *Effect {
				e := baseEffect("slack-channel:#platform-alerts", a)
				e.Transition, e.State = TransitionOccurred, StateOccurred
				e.Rule.Kind = "event"
				e.Trigger.Event = &Event{Type: "risk.accepted", OccurredAt: "2026-11-30T09:00:00Z"}
				return e
			},
			wantStatus: effector.StatusApplied,
			wantPosts:  1,
			wantStates: map[string]string{eventKey: MessagePosted},
		},
		{
			name: "occurred doesn't post twice",
			effect: func() *Effect {
				e := baseEffect("slack-channel:#platform-alerts", a)
				e.Generation, e.Transition, e.State = 5, TransitionOccurred, StateOccurred
				return withRefs(e, "C0PLATFORM1", map[string]*MessageRef{eventKey: {TS: "1.000009", State: MessagePosted}})
			},
			wantStatus: effector.StatusApplied,
			wantStates: map[string]string{eventKey: MessagePosted},
		},
		{
			name:        "unknown channel ID fails with Slack's error",
			effect:      func() *Effect { return baseEffect("slack-channel:C0UNKNOWN99", a) },
			wantStatus:  effector.StatusFailed,
			wantMessage: "Slack channel C0UNKNOWN99 not found (channel_not_found)",
			wantStates:  map[string]string{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFakeSlack(t)
			p := newPlugin(t, f)
			eff := tt.effect()
			conv := dmAlice
			if eff.Applied != nil {
				conv = decodeRefs(eff.Applied.Refs).Conversation
			}
			for _, ts := range tt.seeded {
				f.seed(conv, ts)
			}
			req := request(t, eff, nil)
			var res *proto.Result
			var err error
			if tt.clear {
				res, err = p.Clear(ctx(t), req)
			} else {
				res, err = p.Apply(ctx(t), req)
			}
			require.NoError(t, err)
			assert.Equal(t, tt.wantStatus, res.GetStatus(), res.GetMessage())
			if tt.wantMessage != "" {
				assert.Contains(t, res.GetMessage(), tt.wantMessage)
			}
			assert.Len(t, f.topLevelPosts(), tt.wantPosts, "posts")
			assert.Len(t, f.allUpdates(), tt.wantUpdates, "updates")
			assert.Equal(t, tt.wantReplies, texts(f.replies()), "thread replies")
			if tt.wantUpdated != "" {
				for _, u := range f.allUpdates() {
					assert.Contains(t, u.Text+u.Blocks, tt.wantUpdated)
				}
			}
			refs := resultRefs(t, res)
			assert.Equal(t, tt.wantStates, states(refs))
			if res.GetStatus() == effector.StatusApplied {
				// One permalink per message.
				assert.Len(t, res.GetLinks(), len(refs.Messages))
				for _, l := range res.GetLinks() {
					assert.Equal(t, "message", l.GetRel())
					assert.True(t, strings.HasPrefix(l.GetHref(), "https://"))
				}
			}
		})
	}
}

// on_clear none leaves the messages; revert resolves them like resolve.
func TestClearHonoursOnClear(t *testing.T) {
	for _, tc := range []struct {
		onClear     string
		wantUpdates int
		wantState   string
	}{
		{OnClearNone, 0, MessageOpen},
		{OnClearRevert, 1, MessageResolved},
		{OnClearResolve, 1, MessageResolved},
		{"", 1, MessageResolved},
	} {
		t.Run(tc.onClear, func(t *testing.T) {
			f := newFakeSlack(t)
			p := newPlugin(t, f)
			e := baseEffect("slack-handle:alice")
			e.Generation, e.Transition, e.State = 5, TransitionCleared, StateInactive
			e = withRefs(e, dmAlice, map[string]*MessageRef{subjA: {TS: "1.000001", State: MessageOpen}})
			f.seed(dmAlice, "1.000001")
			req := request(t, e, nil)
			req.OnClear = tc.onClear
			res, err := p.Clear(ctx(t), req)
			require.NoError(t, err)
			assert.Equal(t, effector.StatusApplied, res.GetStatus(), res.GetMessage())
			assert.Len(t, f.allUpdates(), tc.wantUpdates)
			assert.Equal(t, map[string]string{subjA: tc.wantState}, states(resultRefs(t, res)))
			assert.False(t, p.refs.has(e.ID), "a cleared effect is forgotten")
		})
	}
}

// Evidence data that looks like a mention stays plain text in posts, edits and replies:
// nothing is sent with link_names and every mrkdwn object is verbatim.
func TestDataMentionsArePlainText(t *testing.T) {
	f := newFakeSlack(t)
	p := newPlugin(t, f)
	a := subject(subjA, "@channel deploy", map[string]string{"owner": "@security-team"})
	b := subject(subjB, "@here B", map[string]string{"owner": "@group"})
	cfg := map[string]any{"mention": []any{"S0GROUP01"}}
	params := map[string]any{"on": map[string]any{
		"activated": map[string]any{"title": "{{.Subject.Title}}", "text": "{{.Subject.Title}} {{index .Subject.Labels \"owner\"}}"},
		"repeated":  map[string]any{"text": "still {{.Subject.Title}}"},
	}}
	e := baseEffect("slack-channel:C0PLATFORM1", a, b)
	e.Generation = 5
	e = withRefs(e, "C0PLATFORM1", map[string]*MessageRef{subjB: {TS: "1.000002", State: MessageOpen}})
	f.seed("C0PLATFORM1", "1.000002")
	res, err := p.Apply(ctx(t), withParams(t, request(t, e, cfg), params))
	require.NoError(t, err)
	require.Equal(t, effector.StatusApplied, res.GetStatus(), res.GetMessage())

	e.Generation, e.Transition, e.RepeatCount, e.MaxRepeats = 6, TransitionRepeated, 1, 3
	e.Applied = &Applied{Generation: 5, Status: "applied", Refs: res.GetRefs().AsMap()}
	res, err = p.Apply(ctx(t), withParams(t, request(t, e, cfg), params))
	require.NoError(t, err)
	require.Equal(t, effector.StatusApplied, res.GetStatus(), res.GetMessage())

	sent := append(append(f.topLevelPosts(), f.allUpdates()...), f.replies()...)
	require.Len(t, f.topLevelPosts(), 1)
	require.Len(t, f.allUpdates(), 1)
	require.Len(t, f.replies(), 2)
	for _, m := range sent {
		assert.False(t, m.LinkNames, "link_names is never sent")
		assert.Equal(t, strings.Count(m.Blocks, `"type":"mrkdwn"`), strings.Count(m.Blocks, `"verbatim":true`), "every mrkdwn object is verbatim")
		for _, special := range []string{"<!channel>", "<!here>", "<!everyone>"} {
			assert.NotContains(t, m.Text+m.Blocks, special)
		}
	}
	assert.Contains(t, f.topLevelPosts()[0].Blocks, "@channel deploy @security-team")
	assert.Contains(t, f.topLevelPosts()[0].Blocks, "<!subteam^S0GROUP01>", "the operator's mention is linked")
	assert.Contains(t, f.allUpdates()[0].Blocks, "@here B @group")
}

// A message posted again (its old one was deleted) links to the new message, not the old
// one's permalink.
func TestRepostedMessageGetsItsOwnPermalink(t *testing.T) {
	f := newFakeSlack(t)
	p := newPlugin(t, f)
	a := subject(subjA, "A", nil)
	old := "https://acme.slack.com/archives/" + dmAlice + "/p1000001"
	e := baseEffect("slack-handle:alice", a)
	e.Generation = 5
	e = withRefs(e, dmAlice, map[string]*MessageRef{subjA: {TS: "1.000001", State: MessageOpen, Title: "A", Permalink: old}})
	e.Applied.Links = []AppliedLink{{Rel: "message", Href: old, Title: "A"}}
	res, err := p.Apply(ctx(t), request(t, e, nil)) // 1.000001 isn't seeded: deleted
	require.NoError(t, err)
	require.Equal(t, effector.StatusApplied, res.GetStatus(), res.GetMessage())
	require.Len(t, f.topLevelPosts(), 1)
	ts := f.topLevelPosts()[0].TS
	want := "https://acme.slack.com/archives/" + dmAlice + "/p" + strings.ReplaceAll(ts, ".", "")
	require.Len(t, res.GetLinks(), 1)
	assert.Equal(t, want, res.GetLinks()[0].GetHref())
	assert.Equal(t, want, resultRefs(t, res).Messages[subjA].Permalink)
}

// "updated" also resolves open messages of subjects no longer listed, even when
// changes.left doesn't name them (an earlier generation's departure was missed).
func TestUpdatedResolvesUnlistedSubjects(t *testing.T) {
	f := newFakeSlack(t)
	p := newPlugin(t, f)
	a, b := subject(subjA, "A", nil), subject(subjB, "B", nil)
	e := baseEffect("slack-handle:alice", a)
	e.Generation, e.Transition = 5, TransitionUpdated
	e = withRefs(e, dmAlice, map[string]*MessageRef{
		subjA: {TS: "1.000001", State: MessageOpen, Digest: openDigest(t, e, a)},
		subjB: {TS: "1.000002", State: MessageOpen, Title: b.Title},
	})
	f.seed(dmAlice, "1.000001")
	f.seed(dmAlice, "1.000002")
	res, err := p.Apply(ctx(t), request(t, e, nil))
	require.NoError(t, err)
	require.Equal(t, effector.StatusApplied, res.GetStatus(), res.GetMessage())
	assert.Equal(t, map[string]string{subjA: MessageOpen, subjB: MessageResolved}, states(resultRefs(t, res)))
	assert.Equal(t, []string{"No longer matching."}, texts(f.replies()))
	assert.Len(t, f.allUpdates(), 1, "only B is edited")
}

// TestTwoStreamsLifecycle is the Alice example: two failing streams, two DMs, each
// resolved on its own, with repeats and finished in between.
func TestTwoStreamsLifecycle(t *testing.T) {
	f := newFakeSlack(t)
	p := newPlugin(t, f)
	a := subject(subjA, "Stream A", map[string]string{"owner": "alice"})
	b := subject(subjB, "Stream B", map[string]string{"owner": "alice"})

	apply := func(eff *Effect) *proto.Result {
		res, err := p.Apply(ctx(t), request(t, eff, nil))
		require.NoError(t, err)
		require.Equal(t, effector.StatusApplied, res.GetStatus(), res.GetMessage())
		// Like the API: hand back what was reported.
		return res
	}
	next := func(prev *proto.Result, gen uint64, transition string, subjects ...Subject) *Effect {
		e := baseEffect("slack-handle:alice", subjects...)
		e.Generation, e.Transition = gen, transition
		e.Applied = &Applied{Generation: gen - 1, Status: "applied", Refs: prev.GetRefs().AsMap()}
		return e
	}

	r1 := apply(baseEffect("slack-handle:alice", a, b))
	require.Len(t, f.topLevelPosts(), 2)
	for _, m := range f.topLevelPosts() {
		assert.Equal(t, dmAlice, m.Channel)
	}

	// Same generation again (agent retry): nothing new is posted.
	apply(baseEffect("slack-handle:alice", a, b))
	assert.Len(t, f.topLevelPosts(), 2)

	e := next(r1, 2, TransitionRepeated, a, b)
	e.RepeatCount, e.MaxRepeats = 1, 3
	r2 := apply(e)
	assert.Equal(t, []string{"Reminder 1 of 3: still matching.", "Reminder 1 of 3: still matching."}, texts(f.replies()))

	// Stream A passes.
	e = next(r2, 3, TransitionUpdated, b)
	e.Trigger.Changes = Changes{Left: []string{subjA}}
	r3 := apply(e)
	assert.Equal(t, map[string]string{subjA: MessageResolved, subjB: MessageOpen}, states(resultRefs(t, r3)))
	assert.Len(t, f.replies(), 3)

	e = next(r3, 4, TransitionFinished, b)
	e.RepeatCount, e.MaxRepeats = 3, 3
	r4 := apply(e)
	require.Len(t, f.replies(), 4, "one reply, in B's open thread")
	assert.Equal(t, "Reminder 3 of 3. No more reminders.", f.replies()[3].Text)

	// Stream B passes: the effect clears. A's resolve was confirmed by the API (applied
	// refs), so it is dropped from refs.
	e = next(r4, 5, TransitionCleared)
	e.State = StateInactive
	res, err := p.Clear(ctx(t), request(t, e, nil))
	require.NoError(t, err)
	assert.Equal(t, map[string]string{subjB: MessageResolved}, states(resultRefs(t, res)))
	assert.Len(t, f.topLevelPosts(), 2, "never a second message per stream")
	assert.False(t, p.refs.has(e.ID), "a cleared effect is forgotten")
}

func TestRestartUsesAppliedRefs(t *testing.T) {
	f := newFakeSlack(t)
	a := subject(subjA, "Stream A", nil)
	res, err := newPlugin(t, f).Apply(ctx(t), request(t, baseEffect("slack-handle:alice", a), nil))
	require.NoError(t, err)

	// A new plugin process only has the API's applied refs.
	e := baseEffect("slack-handle:alice", a)
	e.Generation, e.Transition = 2, TransitionRedelivered
	e.Applied = &Applied{Generation: 1, Status: "applied", Refs: res.GetRefs().AsMap()}
	res, err = newPlugin(t, f).Apply(ctx(t), request(t, e, nil))
	require.NoError(t, err)
	assert.Equal(t, effector.StatusApplied, res.GetStatus())
	assert.Len(t, f.topLevelPosts(), 1)
	assert.Len(t, f.allUpdates(), 1)
	assert.Equal(t, 1, f.callCount("users.list"), "conversation came from refs")
}

func TestChannelPostsMentionGroups(t *testing.T) {
	f := newFakeSlack(t)
	p := newPlugin(t, f)
	a := subject(subjA, "Stream A", map[string]string{"team": "platform", "_policy_digest": "sha256:x"})
	cfg := map[string]any{"mention": []any{"here", "S0GROUP01"}}
	params := map[string]any{"on": map[string]any{"activated": map[string]any{"title": "Platform evidence failing"}}}

	res, err := p.Apply(ctx(t), withParams(t, request(t, baseEffect("slack-channel:#platform-alerts", a), cfg), params))
	require.NoError(t, err)
	require.Equal(t, effector.StatusApplied, res.GetStatus(), res.GetMessage())
	posts := f.topLevelPosts()
	require.Len(t, posts, 1)
	assert.Equal(t, "C0PLATFORM1", posts[0].Channel)
	assert.False(t, posts[0].LinkNames)
	assert.Contains(t, posts[0].Blocks, "<!here>")
	assert.Contains(t, posts[0].Blocks, "<!subteam^S0GROUP01>")
	assert.Contains(t, posts[0].Blocks, "Platform evidence failing")
	assert.Contains(t, posts[0].Blocks, "team: platform")
	assert.NotContains(t, posts[0].Blocks, "_policy_digest")

	// Channel name lookups are cached.
	_, err = p.Apply(ctx(t), request(t, baseEffect("slack-channel:#payments", a), cfg))
	require.NoError(t, err)
	assert.Equal(t, 1, f.callCount("conversations.list"))

	// DMs don't mention.
	f2 := newFakeSlack(t)
	_, err = newPlugin(t, f2).Apply(ctx(t), request(t, baseEffect("slack-user:U0ALICE0001", a), cfg))
	require.NoError(t, err)
	assert.NotContains(t, f2.topLevelPosts()[0].Blocks, "<!here>")
	assert.NotContains(t, f2.topLevelPosts()[0].Blocks, "subteam")
}

func TestChannelByID(t *testing.T) {
	f := newFakeSlack(t)
	p := newPlugin(t, f)
	res, err := p.Apply(ctx(t), request(t, baseEffect("slack-channel:C0PAYMENTS1", subject(subjA, "A", nil)), nil))
	require.NoError(t, err)
	assert.Equal(t, effector.StatusApplied, res.GetStatus(), res.GetMessage())
	assert.Equal(t, 0, f.callCount("conversations.list"))
}

func TestRateLimit(t *testing.T) {
	t.Run("waits out Retry-After within the deadline", func(t *testing.T) {
		f := newFakeSlack(t)
		p := newPlugin(t, f)
		f.rateLimit["chat.postMessage"] = 1
		res, err := p.Apply(ctx(t), request(t, baseEffect("slack-user:U0ALICE0001", subject(subjA, "A", nil)), nil))
		require.NoError(t, err)
		assert.Equal(t, effector.StatusApplied, res.GetStatus(), res.GetMessage())
		assert.Len(t, f.topLevelPosts(), 1)
	})
	t.Run("fails with the wait when it doesn't fit", func(t *testing.T) {
		f := newFakeSlack(t)
		p := newPlugin(t, f)
		f.rateLimit["chat.postMessage"] = 1
		c, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		res, err := p.Apply(c, request(t, baseEffect("slack-user:U0ALICE0001", subject(subjA, "A", nil), subject(subjB, "B", nil)), nil))
		require.NoError(t, err)
		assert.Equal(t, effector.StatusFailed, res.GetStatus())
		assert.Contains(t, res.GetMessage(), "retry after 1s")
		assert.Equal(t, 1, f.callCount("chat.postMessage"), "stops calling Slack once rate limited")
	})
}

func TestOwnRefsWinOverStaleAppliedRefs(t *testing.T) {
	f := newFakeSlack(t)
	p := newPlugin(t, f)
	a, b := subject(subjA, "A", nil), subject(subjB, "B", nil)
	res, err := p.Apply(ctx(t), request(t, baseEffect("slack-user:U0ALICE0001", a), nil))
	require.NoError(t, err)
	require.Equal(t, effector.StatusApplied, res.GetStatus())

	// A later generation whose applied block predates the first report: the plugin's own
	// refs win, so A isn't posted twice.
	e := baseEffect("slack-user:U0ALICE0001", a, b)
	e.Generation = 2
	res, err = p.Apply(ctx(t), request(t, e, nil))
	require.NoError(t, err)
	assert.Equal(t, effector.StatusApplied, res.GetStatus())
	assert.Len(t, f.topLevelPosts(), 2)
}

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
		SchemeChannel:  `^(#[a-z0-9._-]{1,80}|C[A-Z0-9]{8,})$`,
		SchemeUser:     `^[UW][A-Z0-9]{8,}$`,
		SchemeEmail:    `^[^@\s]+@[^@\s]+$`,
		SchemeHandle:   `^@?[^@\p{C}\p{Z}](?:(?:[^@\p{C}\p{Z}]| ){0,78}[^@\p{C}\p{Z}])?$`,
		SchemeUsername: `^[a-z0-9._-]{1,80}$`,
	}, patterns)
	assert.True(t, json.Valid(m.GetPluginConfigSchema()))
	assert.True(t, json.Valid(c.GetActionConfigSchema()))
	assert.Equal(t, paramsSchema, c.GetParamsSchema())
}
