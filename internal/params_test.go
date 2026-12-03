package internal

import (
	"encoding/json"
	"maps"
	"regexp"
	"slices"
	"testing"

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
