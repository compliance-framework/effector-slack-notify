package internal

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseEffectAcceptsWebhookBody(t *testing.T) {
	eff, err := ParseEffect([]byte(`{"type":"effect.apply","effect":{"id":"eff_1","generation":2,"action":{"effect":"notify"}}}`))
	require.NoError(t, err)
	assert.Equal(t, "eff_1", eff.ID)
	assert.Equal(t, uint64(2), eff.Generation)
	eff, err = ParseEffect([]byte(`{"id":"eff_2","action":{"effect":"notify"}}`))
	require.NoError(t, err)
	assert.Equal(t, "eff_2", eff.ID)
	for _, raw := range []string{``, `{}`, `[1]`, `{"id":`} {
		_, err = ParseEffect([]byte(raw))
		assert.Error(t, err, raw)
	}
}

func TestParseEffectRoundTrip(t *testing.T) {
	e := baseEffect("slack-handle:alice", subject(subjA, "A", map[string]string{"owner": "alice"}))
	e.Trigger.Changes = Changes{Entered: []string{subjA}}
	b, err := json.Marshal(e)
	require.NoError(t, err)
	got, err := ParseEffect(b)
	require.NoError(t, err)
	assert.Equal(t, e, got)
	assert.Equal(t, "not-satisfied", got.Trigger.Subjects[0].document().Status)
	assert.Equal(t, map[string]string{"owner": "alice"}, got.Trigger.Subjects[0].document().Labels)
}

func TestMaxRepeats(t *testing.T) {
	e := baseEffect("slack-handle:alice")
	assert.Equal(t, 0, e.maxRepeats(), "unset")
	e.Action.MaxRepeats, e.MaxRepeats = 3, 7
	assert.Equal(t, 3, e.maxRepeats(), "action.max-repeats wins")
	e.Action.MaxRepeats = 0
	assert.Equal(t, 7, e.maxRepeats(), "top-level fallback")
}

func TestAppliedPermalinks(t *testing.T) {
	e := baseEffect("slack-handle:alice")
	assert.Empty(t, e.appliedPermalinks(), "nothing applied yet")
	e.Applied = &Applied{Links: []AppliedLink{
		{Rel: "message", Href: "https://acme.slack.com/a", Title: "A"},
		{Rel: "message", Href: "https://acme.slack.com/b", Title: "B (resolved)"},
		{Rel: "message", Href: "https://acme.slack.com/c1", Title: "C"},
		{Rel: "message", Href: "https://acme.slack.com/c2", Title: "C (resolved)"},
		{Rel: "evidence", Href: "https://ccf.acme/d", Title: "D"},
	}}
	assert.Equal(t, map[string]string{
		"A": "https://acme.slack.com/a",
		"B": "https://acme.slack.com/b",
	}, e.appliedPermalinks(), "message links only, by title without (resolved); ambiguous titles dropped")
}

func TestSubjectLookupAndTitle(t *testing.T) {
	a := subject(subjA, "A", nil)
	e := baseEffect("slack-handle:alice", a)
	s, ok := e.subject(subjA)
	require.True(t, ok)
	assert.Equal(t, a, s)
	_, ok = e.subject(subjB)
	assert.False(t, ok)
	assert.Equal(t, "A", a.displayTitle())
	assert.Equal(t, subjB, Subject{ID: subjB}.displayTitle(), "falls back to the ID")
	assert.Equal(t, subjectDocument{}, Subject{ID: subjB, Document: json.RawMessage(`not json`)}.document())
}
