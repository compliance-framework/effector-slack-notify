package internal

import (
	"encoding/json"
	"maps"
	"regexp"
	"slices"
	"testing"

	"github.com/compliance-framework/agent/effector"
	"github.com/compliance-framework/agent/effector/proto"
	"github.com/compliance-framework/api/pkg/effector/params"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParamsSchema(t *testing.T) {
	require.NoError(t, params.ValidateSchema(paramsSchema), "the agent refuses a plugin whose schema fails this")

	s, err := params.Parse(paramsSchema)
	require.NoError(t, err)
	for _, path := range []string{
		"layout", "show_labels", "on.activated.style", "on.activated.title", "on.activated.text",
		"on.repeated.reply", "on.repeated.text", "on.finished.reply", "on.finished.text",
		"on.cleared.resolve", "on.cleared.reply", "on.cleared.text", "on.occurred.text",
	} {
		f := s.Lookup(path)
		require.NotNil(t, f, path)
		assert.NotEmpty(t, f.Title, path)
		assert.NotEmpty(t, f.Description, path)
		assert.True(t, f.HasDefault, path)
		if f.Format == params.FormatTemplate {
			assert.Len(t, f.Variables, len(templateVariables), path)
		}
	}
	assert.Equal(t, []string{"short", "detailed"}, s.Lookup("layout").Enum)
	assert.Equal(t, []string{"neutral", "good", "bad", "warning"}, s.Lookup("on.activated.style").Enum)
	for _, path := range []string{"style", "title", "text", "on.activated.post"} {
		assert.Nil(t, s.Lookup(path), "%s: removed (style, title and text live under on.activated)", path)
	}

	// Form hints: every object lists its fields in order, switches before their text, and
	// each reply text shows only while its reply switch is on.
	for path, want := range map[string][]string{
		"":             {"layout", "show_labels", "on"},
		"on":           {"activated", "repeated", "finished", "cleared", "occurred"},
		"on.activated": {"style", "title", "text"},
		"on.repeated":  {"reply", "text"},
		"on.finished":  {"reply", "text"},
		"on.cleared":   {"resolve", "reply", "text"},
		"on.occurred":  {"text"},
	} {
		obj := s
		if path != "" {
			obj = s.Lookup(path)
		}
		require.NotNil(t, obj, path)
		assert.Equal(t, want, obj.Order, path)
		assert.ElementsMatch(t, want, keys(obj.Properties), "%s: x-ccf-order lists every field", path)
	}
	for _, path := range []string{"on.repeated.text", "on.finished.text", "on.cleared.text"} {
		assert.Equal(t, "reply", s.Lookup(path).DependsOn, path)
	}
	var dependent []string
	var collect func(prefix string, o *params.Schema)
	collect = func(prefix string, o *params.Schema) {
		for name, child := range o.Properties {
			if child.DependsOn != "" {
				dependent = append(dependent, prefix+name)
			}
			collect(prefix+name+".", child)
		}
	}
	collect("", s)
	assert.ElementsMatch(t, []string{"on.repeated.text", "on.finished.text", "on.cleared.text"}, dependent)
	for path, title := range map[string]string{
		"on.activated": "When it fires", "on.repeated": "On each reminder", "on.finished": "On the last reminder",
		"on.cleared": "When it clears", "on.occurred": "When an event happens",
	} {
		assert.Equal(t, title, s.Lookup(path).Title, path)
		assert.NotEmpty(t, s.Lookup(path).Description, path)
	}

	// Lowercase snake_case only: the agent's viper lowercases config keys.
	var raw map[string]any
	require.NoError(t, json.Unmarshal(paramsSchema, &raw))
	var walk func(m map[string]any)
	walk = func(m map[string]any) {
		props, _ := m["properties"].(map[string]any)
		for name, child := range props {
			assert.Regexp(t, regexp.MustCompile(`^[a-z][a-z0-9_]*$`), name)
			walk(child.(map[string]any))
		}
	}
	walk(raw)

	// The schema's defaults are the plugin's defaults.
	defaults, err := params.Defaults(paramsSchema)
	require.NoError(t, err)
	want, err := json.Marshal(DefaultParams())
	require.NoError(t, err)
	got, err := json.Marshal(defaults)
	require.NoError(t, err)
	assert.JSONEq(t, string(want), string(got))
}

func TestParseParams(t *testing.T) {
	t.Run("an older agent sends none: defaults", func(t *testing.T) {
		p, err := ParseParams(&proto.EffectRequest{})
		require.NoError(t, err)
		assert.Equal(t, DefaultParams(), p)
	})
	t.Run("partial params keep the other defaults", func(t *testing.T) {
		p, err := ParseParams(withParams(t, &proto.EffectRequest{}, map[string]any{
			"on": map[string]any{"activated": map[string]any{"style": "good"}, "repeated": map[string]any{"reply": false}},
		}))
		require.NoError(t, err)
		want := DefaultParams()
		want.On.Activated.Style, want.On.Repeated.Reply = StyleGood, false
		assert.Equal(t, want, p)
	})
	t.Run("invalid values", func(t *testing.T) {
		_, err := ParseParams(withParams(t, &proto.EffectRequest{}, map[string]any{"layout": "long", "on": map[string]any{"activated": map[string]any{"style": "red"}}}))
		require.Error(t, err)
		assert.Contains(t, err.Error(), `layout: must be "short" or "detailed"`)
		assert.Contains(t, err.Error(), "on.activated.style: must be one of neutral, good, bad, warning")
		_, err = ParseParams(withParams(t, &proto.EffectRequest{}, map[string]any{"show_labels": "yes"}))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "invalid params")
	})
}

func keys(m map[string]*params.Schema) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestStyleMarker(t *testing.T) {
	for style, marker := range map[string]string{
		StyleNeutral: ":white_circle:", StyleGood: ":large_green_circle:",
		StyleBad: ":red_circle:", StyleWarning: ":large_yellow_circle:",
	} {
		p := DefaultParams()
		p.On.Activated.Style = style
		assert.Equal(t, marker, p.marker(), style)
	}
	assert.ElementsMatch(t, styles, slices.Collect(maps.Keys(styleMarkers)), "every style has a marker")
}

// applyWith runs one Apply (or Clear) with params against f and returns the result.
func applyWith(t *testing.T, p *Plugin, e *Effect, prm map[string]any, clear bool) *proto.Result {
	t.Helper()
	req := request(t, e, nil)
	if prm != nil {
		req = withParams(t, req, prm)
	}
	var res *proto.Result
	var err error
	if clear {
		res, err = p.Clear(ctx(t), req)
	} else {
		res, err = p.Apply(ctx(t), req)
	}
	require.NoError(t, err)
	return res
}

func TestOnParams(t *testing.T) {
	a, b := subject(subjA, "A", nil), subject(subjB, "B", nil)
	openAB := func() map[string]*MessageRef {
		return map[string]*MessageRef{
			subjA: {TS: "1.000001", State: MessageOpen, Title: a.Title, URL: a.URL},
			subjB: {TS: "1.000002", State: MessageOpen, Title: b.Title, URL: b.URL},
		}
	}
	seeded := func(f *fakeSlack) {
		f.seed(dmAlice, "1.000001")
		f.seed(dmAlice, "1.000002")
	}
	on := func(transition string, kv map[string]any) map[string]any {
		return map[string]any{"on": map[string]any{transition: kv}}
	}

	t.Run("activated style, title and text word the message", func(t *testing.T) {
		f := newFakeSlack(t)
		res := applyWith(t, newPlugin(t, f), baseEffect("slack-handle:alice", a), on("activated", map[string]any{
			"style": "bad", "title": "Failing: {{.Rule}}", "text": "{{.Subject.Title}} needs a look",
		}), false)
		require.Equal(t, effector.StatusApplied, res.GetStatus(), res.GetMessage())
		require.Len(t, f.topLevelPosts(), 1)
		m := f.topLevelPosts()[0]
		assert.Contains(t, m.Blocks, ":red_circle:")
		assert.Contains(t, m.Blocks, "Failing: ")
		assert.Contains(t, m.Blocks, "A needs a look")
	})
	t.Run("entered subjects are always posted", func(t *testing.T) {
		f := newFakeSlack(t)
		seeded(f)
		c := subject(subjC, "C", nil)
		e := withRefs(baseEffect("slack-handle:alice", a, b, c), dmAlice, openAB())
		e.Generation, e.Transition = 5, TransitionUpdated
		e.Trigger.Changes = Changes{Entered: []string{subjC}}
		res := applyWith(t, newPlugin(t, f), e, nil, false)
		require.Equal(t, effector.StatusApplied, res.GetStatus(), res.GetMessage())
		assert.Len(t, f.topLevelPosts(), 1)
		assert.Equal(t, map[string]string{subjA: MessageOpen, subjB: MessageOpen, subjC: MessageOpen}, states(resultRefs(t, res)))
	})
	for _, tc := range []struct {
		transition string
		state      string
	}{{TransitionRepeated, StateActive}, {TransitionFinished, StateFinished}} {
		t.Run(tc.transition+" reply off and custom text", func(t *testing.T) {
			f := newFakeSlack(t)
			seeded(f)
			e := withRefs(baseEffect("slack-handle:alice", a, b), dmAlice, openAB())
			e.Generation, e.Transition, e.State, e.RepeatCount, e.Action.MaxRepeats = 5, tc.transition, tc.state, 2, 3
			p := newPlugin(t, f)
			res := applyWith(t, p, e, on(tc.transition, map[string]any{"reply": false}), false)
			require.Equal(t, effector.StatusApplied, res.GetStatus(), res.GetMessage())
			assert.Empty(t, f.replies())

			e.Generation = 6
			res = applyWith(t, p, e, on(tc.transition, map[string]any{"text": "{{.Subject.Title}}: {{.Transition}} {{.RepeatCount}}/{{.MaxRepeats}}"}), false)
			require.Equal(t, effector.StatusApplied, res.GetStatus(), res.GetMessage())
			assert.Equal(t, []string{"A: " + tc.transition + " 2/3", "B: " + tc.transition + " 2/3"}, texts(f.replies()))
		})
	}
	clearCases := []struct {
		name        string
		cleared     map[string]any
		wantUpdates int
		wantReplies []string
	}{
		{"resolve and reply (defaults)", nil, 1, []string{"No longer matching."}},
		{"resolve off", map[string]any{"resolve": false}, 0, []string{"No longer matching."}},
		{"reply off", map[string]any{"reply": false}, 1, nil},
		{"both off", map[string]any{"resolve": false, "reply": false}, 0, nil},
		{"custom text", map[string]any{"text": "{{.Subject.Title}} is fine now ({{.Transition}})"}, 1, nil},
	}
	for _, tc := range clearCases {
		t.Run("updated left: "+tc.name, func(t *testing.T) {
			f := newFakeSlack(t)
			seeded(f)
			e := withRefs(baseEffect("slack-handle:alice", b), dmAlice, openAB())
			e.Generation, e.Transition = 5, TransitionUpdated
			e.Trigger.Changes = Changes{Left: []string{subjA}}
			e.Applied.Refs["messages"].(map[string]any)[subjB].(map[string]any)["digest"] = openDigest(t, e, b)
			var prm map[string]any
			if tc.cleared != nil {
				prm = on("cleared", tc.cleared)
			}
			p := newPlugin(t, f)
			res := applyWith(t, p, e, prm, false)
			require.Equal(t, effector.StatusApplied, res.GetStatus(), res.GetMessage())
			assert.Len(t, f.allUpdates(), tc.wantUpdates)
			want := tc.wantReplies
			if tc.name == "custom text" {
				want = []string{"A is fine now (updated)"}
			}
			assert.Equal(t, want, texts(f.replies()))
			assert.Equal(t, map[string]string{subjA: MessageResolved, subjB: MessageOpen}, states(resultRefs(t, res)))

			// The resolved subject is never handled again.
			e2 := withRefs(baseEffect("slack-handle:alice", b), dmAlice, resultRefs(t, res).Messages)
			e2.Generation, e2.Transition = 6, TransitionUpdated
			e2.Applied.Refs["messages"].(map[string]any)[subjB].(map[string]any)["digest"] = openDigest(t, e2, b)
			applyWith(t, p, e2, prm, false)
			assert.Len(t, f.allUpdates(), tc.wantUpdates)
			assert.Len(t, f.replies(), len(want))
		})
	}
	t.Run("cleared with reply off only edits", func(t *testing.T) {
		f := newFakeSlack(t)
		seeded(f)
		e := withRefs(baseEffect("slack-handle:alice"), dmAlice, openAB())
		e.Generation, e.Transition, e.State = 5, TransitionCleared, StateInactive
		res := applyWith(t, newPlugin(t, f), e, on("cleared", map[string]any{"reply": false}), true)
		require.Equal(t, effector.StatusApplied, res.GetStatus(), res.GetMessage())
		assert.Len(t, f.allUpdates(), 2)
		assert.Empty(t, f.replies())
	})
	t.Run("occurred custom text", func(t *testing.T) {
		f := newFakeSlack(t)
		e := baseEffect("slack-channel:#platform-alerts", a)
		e.Transition, e.State = TransitionOccurred, StateOccurred
		e.Trigger.Event = &Event{Type: "risk.accepted"}
		res := applyWith(t, newPlugin(t, f), e, on("occurred", map[string]any{"text": "Accepted: {{.Subject.Title}}"}), false)
		require.Equal(t, effector.StatusApplied, res.GetStatus(), res.GetMessage())
		require.Len(t, f.topLevelPosts(), 1)
		assert.Equal(t, "Accepted: A", f.topLevelPosts()[0].Text)
	})
}

func TestTemplateErrorFailsTheCall(t *testing.T) {
	a := subject(subjA, "A", nil)
	for name, prm := range map[string]map[string]any{
		"parse":                 {"on": map[string]any{"activated": map[string]any{"text": "{{.Subject.Title"}}},
		"execute":               {"on": map[string]any{"activated": map[string]any{"title": "{{.Subject.Nope}}"}}},
		"unused reply template": {"on": map[string]any{"finished": map[string]any{"text": "{{if}}"}}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeSlack(t)
			res := applyWith(t, newPlugin(t, f), baseEffect("slack-handle:alice", a), prm, false)
			assert.Equal(t, effector.StatusFailed, res.GetStatus())
			assert.Contains(t, res.GetMessage(), "params ")
			assert.Empty(t, f.topLevelPosts(), "nothing is posted")
		})
	}
	t.Run("reply template", func(t *testing.T) {
		f := newFakeSlack(t)
		f.seed(dmAlice, "1.000001")
		e := withRefs(baseEffect("slack-handle:alice", a), dmAlice, map[string]*MessageRef{subjA: {TS: "1.000001", State: MessageOpen}})
		e.Generation, e.Transition, e.RepeatCount = 5, TransitionRepeated, 1
		e.Applied.Refs["messages"].(map[string]any)[subjA].(map[string]any)["digest"] = openDigest(t, e, a)
		res := applyWith(t, newPlugin(t, f), e, map[string]any{"on": map[string]any{"repeated": map[string]any{"text": "{{.Nope}}"}}}, false)
		assert.Equal(t, effector.StatusFailed, res.GetStatus())
		assert.Contains(t, res.GetMessage(), "params on.repeated.text")
		assert.Empty(t, f.replies())
	})
}

// A rule's params changed: the agent redelivers, and every open message is re-rendered.
func TestRedeliveredReRendersWithNewParams(t *testing.T) {
	f := newFakeSlack(t)
	p := newPlugin(t, f)
	a, b := subject(subjA, "A", nil), subject(subjB, "B", nil)
	res := applyWith(t, p, baseEffect("slack-handle:alice", a, b), nil, false)
	require.Equal(t, effector.StatusApplied, res.GetStatus(), res.GetMessage())
	for _, m := range f.topLevelPosts() {
		assert.Contains(t, m.Blocks, ":white_circle:")
	}

	e := baseEffect("slack-handle:alice", a, b)
	e.Generation, e.Transition = 2, TransitionRedelivered
	e.Applied = &Applied{Generation: 1, Status: "applied", Refs: res.GetRefs().AsMap()}
	res = applyWith(t, p, e, map[string]any{"on": map[string]any{"activated": map[string]any{"style": "good", "text": "{{.Subject.Title}} is compliant"}}}, false)
	require.Equal(t, effector.StatusApplied, res.GetStatus(), res.GetMessage())
	updates := f.allUpdates()
	require.Len(t, updates, 2)
	for _, u := range updates {
		assert.Contains(t, u.Blocks, ":large_green_circle:")
		assert.Contains(t, u.Blocks, "is compliant")
	}
	assert.Len(t, f.topLevelPosts(), 2, "edited, not re-posted")
}
