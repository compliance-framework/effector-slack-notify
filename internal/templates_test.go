package internal

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// testTemplates parses the default templates changed by set.
func testTemplates(t *testing.T, set func(*Params)) textTemplates {
	t.Helper()
	p := DefaultParams()
	if set != nil {
		set(p)
	}
	tpl, err := parseTemplates(p)
	require.NoError(t, err)
	return tpl
}

func TestTemplateVariables(t *testing.T) {
	eff := baseEffect("slack-handle:alice", subject(subjA, "Branch protection", map[string]string{"owner": "alice", "team": "platform"}))
	eff.Transition, eff.RepeatCount, eff.Action.MaxRepeats = TransitionRepeated, 2, 3
	s := eff.Trigger.Subjects[0]
	for tpl, want := range map[string]string{
		"{{.Rule}}":                         "Evidence must pass",
		"{{.Transition}}":                   "repeated",
		"{{.RepeatCount}}/{{.MaxRepeats}}":  "2/3",
		"{{.Subject.Title}}":                "Branch protection",
		"{{.Subject.Status}}":               "not-satisfied",
		"{{.Subject.URL}}":                  "https://ccf.acme/evidence/" + subjA,
		`{{index .Subject.Labels "owner"}}`: "alice",
		"{{.Subject.MatchedSince}}":         "2026-11-30T08:40:00Z",
		"{{.Target}}":                       "slack-handle:alice",
		"{{upper .Subject.Title}}":          "BRANCH PROTECTION",
		"{{lower .Rule}}":                   "evidence must pass",
		"{{range $k, $v := .Subject.Labels}}{{$k}}={{$v}} {{end}}": "owner=alice team=platform",
		`{{index .Subject.Labels "missing"}}`:                      "",
		`{{default "none" (index .Subject.Labels "missing")}}`:     "none",
		`{{printf "%03d" .RepeatCount}}`:                           "002",
	} {
		t.Run(tpl, func(t *testing.T) {
			got, err := testTemplates(t, func(p *Params) { p.On.Activated.Text = tpl }).execute(tplText, data(eff, s), true)
			require.NoError(t, err)
			assert.Equal(t, want, got)
		})
	}
}

func TestTemplateDefaults(t *testing.T) {
	s := subject(subjA, "A", nil)
	tpl := testTemplates(t, nil)
	render := func(e *Effect, path string) string {
		t.Helper()
		got, err := tpl.execute(path, data(e, s), true)
		require.NoError(t, err)
		return got
	}
	e := baseEffect("slack-handle:alice", s)
	assert.Equal(t, "Evidence must pass", render(e, tplTitle))
	assert.Equal(t, "A", render(e, tplText))
	e.Transition, e.RepeatCount, e.Action.MaxRepeats = TransitionRepeated, 2, 3
	assert.Equal(t, "Reminder 2 of 3: still matching.", render(e, tplRepeated))
	e.Action.MaxRepeats = 0
	assert.Equal(t, "Reminder 2: still matching.", render(e, tplRepeated))

	// The last repeat arrives as finished; a missing count or max is filled from the other.
	e.Transition = TransitionFinished
	for _, tc := range []struct{ n, max int }{{3, 3}, {0, 3}, {3, 0}} {
		e.RepeatCount, e.Action.MaxRepeats = tc.n, tc.max
		assert.Equal(t, "Reminder 3 of 3. No more reminders.", render(e, tplFinished), "%d of %d", tc.n, tc.max)
	}
	assert.Equal(t, "No longer matching.", render(e, tplCleared))
	assert.Equal(t, "Evidence must pass: A", render(e, tplOccurred))
	_, err := tpl.execute("on.nope.text", data(e, s), true)
	assert.EqualError(t, err, "params on.nope.text: no such template")
}

func TestTemplateSafety(t *testing.T) {
	eff := baseEffect("slack-handle:alice", subject(subjA, "A <b> & c", nil))
	s := eff.Trigger.Subjects[0]

	t.Run("parse errors and refused constructs", func(t *testing.T) {
		for tpl, want := range map[string]string{
			"{{.Rule":                               "params on.activated.text: template: on.activated.text:1: unclosed action",
			`{{define "x"}}{{template "x"}}{{end}}`: "define, block and template aren't supported",
			`{{block "x" .}}y{{end}}`:               "define, block and template aren't supported",
			"{{range 1000000000}}x{{end}}":          "range is only supported over .Subject.Labels",
			"{{range .Subject.Labels}}{{range $.Subject.Labels}}x{{end}}{{end}}": "range can't be nested",
			"{{if .Rule}}{{range 3}}{{end}}{{end}}":                              "range is only supported over .Subject.Labels",
			"{{with .Rule}}{{range 3}}{{end}}{{end}}":                            "range is only supported over .Subject.Labels",
			"{{exec}}":                                                           `function "exec" not defined`,
		} {
			p := DefaultParams()
			p.On.Activated.Text = tpl
			_, err := parseTemplates(p)
			require.Error(t, err, tpl)
			assert.Contains(t, err.Error(), want)
		}
	})
	t.Run("execution errors", func(t *testing.T) {
		for _, tpl := range []string{"{{.Nope}}", `{{printf "%999999999d" 1}}`, `{{printf "%*d" 99999 1}}`, "{{index .Rule 99}}",
			// Argument indexes let a computed width or precision past the check.
			`{{printf "%[1]*d" 999999 1}}`, `{{printf "%.[1]*f" 999999 1.0}}`,
			`{{len (printf "%-[2]*[1]d" 1 999999)}}`, `{{printf "%5.[1]*f" 999999 1.0}}`,
			`{{printf "%.1000f" 1.0}}`, `{{printf "%[1]d" 1}}`} {
			_, err := testTemplates(t, func(p *Params) { p.On.Activated.Text = tpl }).execute(tplText, data(eff, s), true)
			require.Error(t, err, tpl)
			assert.Contains(t, err.Error(), "params on.activated.text:")
		}
	})
	t.Run("printf with small literal widths works", func(t *testing.T) {
		tpl := testTemplates(t, func(p *Params) { p.On.Activated.Text = `{{printf "%-5s|%03d|%.2f|100%%" "ab" 7 1.5}}` })
		got, err := tpl.execute(tplText, data(eff, s), true)
		require.NoError(t, err)
		assert.Equal(t, "ab   |007|1.50|100%", got)
	})
	t.Run("output is capped", func(t *testing.T) {
		long := strings.Repeat("x", 5000)
		tpl := testTemplates(t, func(p *Params) { p.On.Activated.Text = long + "{{range .Subject.Labels}}{{end}}" })
		got, err := tpl.execute(tplText, data(eff, s), true)
		require.NoError(t, err)
		assert.Len(t, []rune(got), maxRendered)
		assert.True(t, strings.HasSuffix(got, "…"))
	})
	t.Run("values are escaped for mrkdwn only", func(t *testing.T) {
		tpl := testTemplates(t, func(p *Params) { p.On.Activated.Text = "<{{.Subject.URL}}|{{.Subject.Title}}>" })
		got, err := tpl.execute(tplText, data(eff, s), true)
		require.NoError(t, err)
		assert.Equal(t, "<https://ccf.acme/evidence/"+subjA+"|A &lt;b&gt; &amp; c>", got)
		got, err = tpl.execute(tplText, data(eff, s), false)
		require.NoError(t, err)
		assert.Equal(t, "<https://ccf.acme/evidence/"+subjA+"|A <b> & c>", got)
	})
}

func TestTruncate(t *testing.T) {
	assert.Equal(t, "abc", truncate("abc", 3))
	assert.Equal(t, "ab…", truncate("abcd", 3))
	assert.Equal(t, "é…", truncate("éééé", 2), "cuts characters, not bytes")
	assert.Empty(t, truncate("abc", 0))
	assert.Equal(t, "a &amp; &lt;b&gt;", esc("a & <b>"))
}
