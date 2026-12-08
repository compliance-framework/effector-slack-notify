package internal

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseEffect(t *testing.T) {
	eff, err := ParseEffect([]byte(`{"id":"eff_2","generation":2,"action":{"effect":"notify"}}`))
	require.NoError(t, err)
	assert.Equal(t, "eff_2", eff.ID)
	assert.Equal(t, uint64(2), eff.Generation)
	for _, raw := range []string{``, `{}`, `[1]`, `{"id":`} {
		_, err = ParseEffect([]byte(raw))
		assert.Error(t, err, raw)
	}
}

// The agent passes the effect object itself. A whole webhook body is not unwrapped: it
// decodes as an effect with no id, and is refused.
func TestParseEffectRefusesWebhookBody(t *testing.T) {
	_, err := ParseEffect([]byte(`{"type":"effect.apply","agent-id":"agt_1","effect":{"id":"eff_1","generation":2,"action":{"effect":"notify"}}}`))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "no id")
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
