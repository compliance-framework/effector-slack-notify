package internal

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/slack-go/slack"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func blocksText(t *testing.T, m message) string {
	t.Helper()
	b, err := json.Marshal(m.Blocks)
	require.NoError(t, err)
	return unescapeJSON(string(b))
}

// testRenderer renders with the defaults changed by set.
func testRenderer(t *testing.T, channel bool, mention []string, set func(*Params)) *renderer {
	t.Helper()
	p := DefaultParams()
	if set != nil {
		set(p)
	}
	rd, err := newRenderer(p, &ActionConfig{Mention: mention}, channel)
	require.NoError(t, err)
	return rd
}

func mustOpen(t *testing.T, rd *renderer, e *Effect, s Subject) message {
	t.Helper()
	m, err := rd.open(e, s)
	require.NoError(t, err)
	return m
}

func TestRenderLayouts(t *testing.T) {
	eff := baseEffect("slack-channel:#platform-alerts")
	s := subject(subjA, "Branch <protection>", map[string]string{"team": "platform", "_agent": "a1"})
	mention := []string{"S0ONCALL01", "here"}

	t.Run("detailed, neutral by default", func(t *testing.T) {
		m := mustOpen(t, testRenderer(t, true, mention, nil), eff, s)
		require.Len(t, m.Blocks, 4)
		assert.Equal(t, slack.MBTHeader, m.Blocks[0].BlockType())
		text := blocksText(t, m)
		assert.Contains(t, text, `"text":"Evidence must pass"`)
		assert.Contains(t, text, "<!subteam^S0ONCALL01> <!here>")
		assert.Contains(t, text, ":white_circle: Branch &lt;protection&gt;")
		assert.Contains(t, text, "not-satisfied")
		assert.Contains(t, text, "*Matching since*")
		assert.Contains(t, text, "<!date^")
		assert.Contains(t, text, "team: platform")
		assert.NotContains(t, text, "_agent")
		assert.Contains(t, text, "<https://ccf.acme/evidence/4d1a0000-aaaa|View evidence>")
		assert.Contains(t, text, "View effect in CCF")
		assert.NotContains(t, text, ":red_circle:")
		assert.NotContains(t, text, "Failing")
		assert.Equal(t, "Evidence must pass: Branch &lt;protection&gt;", m.Text)
	})
	t.Run("short", func(t *testing.T) {
		m := mustOpen(t, testRenderer(t, true, nil, func(p *Params) { p.Layout = LayoutShort }), eff, s)
		require.Len(t, m.Blocks, 1)
		assert.Equal(t, slack.MBTSection, m.Blocks[0].BlockType())
		text := blocksText(t, m)
		assert.Contains(t, text, ":white_circle: *Evidence must pass* · Branch &lt;protection&gt; · *not-satisfied* since")
		assert.Contains(t, text, "|evidence>")
		assert.Contains(t, text, "|effect>")
	})
	t.Run("show_labels off", func(t *testing.T) {
		m := mustOpen(t, testRenderer(t, false, nil, func(p *Params) { p.ShowLabels = false }), eff, s)
		require.Len(t, m.Blocks, 3)
		assert.NotContains(t, blocksText(t, m), "team: platform")
	})
	t.Run("resolved falls back to refs when the subject isn't listed", func(t *testing.T) {
		ref := &MessageRef{TS: "1", State: MessageOpen, Title: "Old stream", URL: "https://ccf.acme/evidence/old"}
		for _, layout := range []string{LayoutShort, LayoutDetailed} {
			rd := testRenderer(t, true, []string{"S0ONCALL01"}, func(p *Params) { p.Layout = layout })
			m, err := rd.resolved(eff, "old", ref, "the rule was disabled")
			require.NoError(t, err)
			text := blocksText(t, m)
			assert.Contains(t, text, ":white_check_mark:")
			assert.Contains(t, text, "~Old stream~", "the text is struck through")
			assert.Contains(t, text, "No longer matching: the rule was disabled")
			assert.NotContains(t, text, "subteam", "resolved messages don't mention")
			assert.Equal(t, "Evidence must pass: Old stream is no longer matching", m.Text)
		}
	})
	t.Run("digest changes with content", func(t *testing.T) {
		rd := testRenderer(t, true, mention, nil)
		m1 := mustOpen(t, rd, eff, s)
		s2 := s
		s2.Document = json.RawMessage(`{"status":"failure"}`)
		assert.NotEqual(t, m1.digest(), mustOpen(t, rd, eff, s2).digest())
		assert.Equal(t, m1.digest(), mustOpen(t, rd, eff, s).digest())
	})
	t.Run("event", func(t *testing.T) {
		e := baseEffect("slack-channel:#grc", s)
		e.Trigger.Event = &Event{Type: "risk.accepted", OccurredAt: "2026-11-30T09:00:00Z"}
		m, err := testRenderer(t, true, mention, nil).event(e)
		require.NoError(t, err)
		text := blocksText(t, m)
		assert.Contains(t, text, ":white_circle: Evidence must pass: Branch &lt;protection&gt;")
		assert.Contains(t, text, "risk.accepted")
		assert.Contains(t, text, "<!subteam^S0ONCALL01>")
		m, err = testRenderer(t, false, nil, func(p *Params) { p.On.Occurred.Text = "Risk {{.Subject.Title}} accepted" }).event(e)
		require.NoError(t, err)
		assert.Equal(t, "Risk Branch &lt;protection&gt; accepted", m.Text)
	})
}

func TestStyleMarkers(t *testing.T) {
	eff := baseEffect("slack-user:U0ALICE0001")
	s := subject(subjA, "A", nil)
	for style, marker := range map[string]string{
		StyleNeutral: ":white_circle:", StyleGood: ":large_green_circle:",
		StyleBad: ":red_circle:", StyleWarning: ":large_yellow_circle:",
	} {
		t.Run(style, func(t *testing.T) {
			for _, layout := range []string{LayoutShort, LayoutDetailed} {
				m := mustOpen(t, testRenderer(t, false, nil, func(p *Params) { p.On.Activated.Style, p.Layout = style, layout }), eff, s)
				assert.Contains(t, blocksText(t, m), marker+" ")
			}
		})
	}
}

// sectionTexts are the mrkdwn texts of every section block (text and fields).
func sectionTexts(m message) []string {
	var out []string
	for _, b := range m.Blocks {
		sb, ok := b.(*slack.SectionBlock)
		if !ok {
			continue
		}
		if sb.Text != nil {
			out = append(out, sb.Text.Text)
		}
		for _, f := range sb.Fields {
			out = append(out, f.Text)
		}
	}
	return out
}

func TestRenderFitsSlackLimits(t *testing.T) {
	long := strings.Repeat("x", maxRendered+500)
	eff := baseEffect("slack-channel:#platform-alerts", subject(subjA, "A <b>", map[string]string{"team": "platform"}))
	s := eff.Trigger.Subjects[0]
	ref := &MessageRef{TS: "1", State: MessageOpen, Title: "A", URL: s.URL}
	for _, layout := range []string{LayoutShort, LayoutDetailed} {
		rd := testRenderer(t, true, []string{"S0ONCALL01", "here"}, func(p *Params) {
			p.Layout, p.On.Activated.Title, p.On.Activated.Text, p.On.Occurred.Text = layout, long, long+"\n"+long, long
		})
		open := mustOpen(t, rd, eff, s)
		resolved, err := rd.resolved(eff, subjA, ref, "the rule was disabled")
		require.NoError(t, err)
		ev, err := rd.event(eff)
		require.NoError(t, err)
		for name, m := range map[string]message{"open": open, "resolved": resolved, "event": ev} {
			texts := sectionTexts(m)
			require.NotEmpty(t, texts, "%s %s", layout, name)
			for _, txt := range texts {
				assert.LessOrEqual(t, len([]rune(txt)), maxSectionText, "%s %s: Slack rejects longer section text", layout, name)
			}
		}
		// What follows the text (links) survives the cut.
		if layout == LayoutShort {
			assert.Contains(t, sectionTexts(open)[0], "|effect>")
		}
	}
}

func TestFallbackIsEscaped(t *testing.T) {
	eff := baseEffect("slack-channel:#a", subject(subjA, "<!channel> hi", nil))
	s := eff.Trigger.Subjects[0]
	rd := testRenderer(t, true, nil, func(p *Params) { p.On.Activated.Title = "{{.Subject.Title}}" })
	m := mustOpen(t, rd, eff, s)
	assert.NotContains(t, m.Text, "<!channel>")
	ref := &MessageRef{TS: "1", State: MessageOpen, Title: "<!here>", URL: "u"}
	r, err := rd.resolved(eff, "gone", ref, "")
	require.NoError(t, err)
	assert.NotContains(t, r.Text, "<!")
}

// TestDataMentionsStayPlainText: "@channel", "@here" or a group handle in evidence data is
// plain text. Messages are posted without link_names and every mrkdwn object is verbatim,
// so Slack links only the explicit <!…> markup of the operator's mentions.
func TestDataMentionsStayPlainText(t *testing.T) {
	eff := baseEffect("slack-channel:#a", subject(subjA, "@channel deploy @here", map[string]string{"owner": "@security-team"}))
	s := eff.Trigger.Subjects[0]
	ref := &MessageRef{TS: "1", State: MessageOpen, Title: "@channel old", URL: "u"}
	for _, layout := range []string{LayoutShort, LayoutDetailed} {
		rd := testRenderer(t, true, []string{"S0ONCALL01"}, func(p *Params) {
			p.Layout = layout
			p.On.Activated.Title = "{{.Subject.Title}}"
			p.On.Activated.Text = "{{.Subject.Title}} owned by {{index .Subject.Labels \"owner\"}}"
			p.On.Occurred.Text = "{{.Subject.Title}}"
		})
		open := mustOpen(t, rd, eff, s)
		resolved, err := rd.resolved(eff, "gone", ref, "")
		require.NoError(t, err)
		ev, err := rd.event(eff)
		require.NoError(t, err)
		for name, m := range map[string]message{"open": open, "resolved": resolved, "event": ev} {
			text := blocksText(t, m)
			assert.Contains(t, text, "@channel", "%s %s", layout, name)
			assert.Equal(t, strings.Count(text, `"type":"mrkdwn"`), strings.Count(text, `"verbatim":true`), "%s %s: every mrkdwn object is verbatim", layout, name)
			for _, special := range []string{"<!channel>", "<!here>", "<!everyone>", "<@", "<#"} {
				assert.NotContains(t, text, special, "%s %s", layout, name)
				assert.NotContains(t, m.Text, special, "%s %s", layout, name)
			}
			assert.Equal(t, name != "resolved", strings.Contains(text, "<!subteam^S0ONCALL01>"), "%s %s: only the operator's mention is linked", layout, name)
		}
		assert.Contains(t, blocksText(t, open), "@security-team")
	}
}

func TestRenderTitleAndReplies(t *testing.T) {
	eff := baseEffect("slack-handle:alice", subject(subjA, "A <b> & c", nil))
	s := eff.Trigger.Subjects[0]
	t.Run("values are escaped in mrkdwn, not in the plain title", func(t *testing.T) {
		rd := testRenderer(t, false, nil, func(p *Params) {
			p.On.Activated.Title = "{{.Subject.Title}}"
			p.On.Activated.Text = "<{{.Subject.URL}}|{{.Subject.Title}}>"
		})
		text := blocksText(t, mustOpen(t, rd, eff, s))
		assert.Contains(t, text, `"text":"A <b> & c"`, "header is plain text")
		assert.Contains(t, text, "<https://ccf.acme/evidence/"+subjA+"|A &lt;b&gt; &amp; c>")
	})
	t.Run("empty title falls back", func(t *testing.T) {
		m := mustOpen(t, testRenderer(t, false, nil, func(p *Params) { p.On.Activated.Title = "" }), eff, s)
		assert.Contains(t, blocksText(t, m), `"text":"CCF notification"`)
	})
	t.Run("a title or text that fails to render is an error", func(t *testing.T) {
		for _, set := range []func(*Params){
			func(p *Params) { p.On.Activated.Title = "{{.Nope}}" },
			func(p *Params) { p.On.Activated.Text = "{{.Nope}}" },
		} {
			rd := testRenderer(t, false, nil, set)
			_, err := rd.open(eff, s)
			assert.Error(t, err)
			_, err = rd.resolved(eff, subjA, &MessageRef{TS: "1"}, "")
			assert.Error(t, err)
		}
	})
	t.Run("replies render their template for the subject", func(t *testing.T) {
		e := baseEffect("slack-handle:alice", s)
		e.Transition, e.RepeatCount, e.Action.MaxRepeats = TransitionRepeated, 1, 2
		got, err := testRenderer(t, false, nil, nil).reply(tplRepeated, e, s)
		require.NoError(t, err)
		assert.Equal(t, "Reminder 1 of 2: still matching.", got)
	})
}

func TestClearReason(t *testing.T) {
	assert.Equal(t, "the rule was disabled", clearReason(TransitionDisabled))
	assert.Equal(t, "the rule action was removed", clearReason(TransitionRemoved))
	assert.Empty(t, clearReason(TransitionCleared))
}

// unescapeJSON undoes encoding/json's HTML escaping so tests can look for Slack markup.
func unescapeJSON(s string) string {
	return strings.NewReplacer(`\u003c`, "<", `\u003e`, ">", `\u0026`, "&").Replace(s)
}
