package internal

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Confirmed resolved messages are dropped from refs; the event message is kept so it is
// never posted twice.
func TestPruneConfirmedKeepsEvent(t *testing.T) {
	refs := &Refs{Conversation: dmAlice, Messages: map[string]*MessageRef{
		subjA:    {TS: "1", State: MessageResolved},
		subjB:    {TS: "2", State: MessageResolved}, // resolve not confirmed yet
		subjC:    {TS: "3", State: MessageOpen},
		eventKey: {TS: "4", State: MessagePosted},
	}}
	e := withRefs(baseEffect("slack-handle:alice"), dmAlice, map[string]*MessageRef{
		subjA:    {TS: "1", State: MessageResolved},
		subjB:    {TS: "2", State: MessageOpen},
		subjC:    {TS: "3", State: MessageOpen},
		eventKey: {TS: "4", State: MessagePosted},
	})
	refs.pruneConfirmed(e)
	assert.Equal(t, map[string]string{subjB: MessageResolved, subjC: MessageOpen, eventKey: MessagePosted}, states(refs))

	// A resolved message the API has with another ts (a re-post) isn't confirmed.
	refs = &Refs{Messages: map[string]*MessageRef{subjA: {TS: "9", State: MessageResolved}}}
	refs.pruneConfirmed(e)
	assert.Equal(t, map[string]string{subjA: MessageResolved}, states(refs))
}

func TestOpenKeys(t *testing.T) {
	refs := &Refs{Messages: map[string]*MessageRef{
		subjC:    {TS: "3", State: MessageOpen},
		subjA:    {TS: "1", State: MessageOpen},
		subjB:    {TS: "2", State: MessageResolved},
		eventKey: {TS: "4", State: MessagePosted},
	}}
	assert.Equal(t, []string{subjA, subjC}, refs.openKeys())
	assert.Equal(t, []string{subjA, subjB, subjC, eventKey}, refs.sortedKeys())
	_, ok := refs.open(subjB)
	assert.False(t, ok, "resolved")
	m, ok := refs.open(subjA)
	require.True(t, ok)
	assert.Equal(t, "1", m.TS)
	refs.Messages[subjA].TS = ""
	_, ok = refs.open(subjA)
	assert.False(t, ok, "no ts")
}

func TestDecodeRefs(t *testing.T) {
	assert.Equal(t, &Refs{Messages: map[string]*MessageRef{}}, decodeRefs(nil))
	refs := decodeRefs(map[string]any{
		"conversation": "C0PLATFORM1",
		"messages": map[string]any{
			subjA: map[string]any{"ts": "1.000001", "state": "open", "reply-generation": 4.0},
			subjB: nil,
		},
		"unknown": "ignored",
	})
	assert.Equal(t, "C0PLATFORM1", refs.Conversation)
	assert.Equal(t, map[string]*MessageRef{subjA: {TS: "1.000001", State: MessageOpen, ReplyGeneration: 4}}, refs.Messages)
	assert.Equal(t, &Refs{Messages: map[string]*MessageRef{}}, decodeRefs(map[string]any{"messages": "not a map"}))
}

func TestRefsToStructCarriesTheFullMessagesMap(t *testing.T) {
	s, err := (&Refs{Conversation: dmAlice}).toStruct()
	require.NoError(t, err)
	assert.Equal(t, map[string]any{"conversation": dmAlice, "messages": map[string]any{}}, s.AsMap(),
		"an empty map, so the API's key-by-key merge replaces the old one")

	refs := &Refs{Conversation: dmAlice, Messages: map[string]*MessageRef{subjA: {TS: "1", State: MessageOpen, Digest: "d"}}}
	s, err = refs.toStruct()
	require.NoError(t, err)
	assert.Equal(t, refs, decodeRefs(s.AsMap()))
}

func TestRefStorePrefersOwnRefs(t *testing.T) {
	store := newRefStore()
	e := withRefs(baseEffect("slack-handle:alice"), dmAlice, map[string]*MessageRef{subjA: {TS: "1", State: MessageOpen}})
	assert.Equal(t, map[string]string{subjA: MessageOpen}, states(store.load(e)), "the API's applied refs")
	assert.Equal(t, &Refs{Messages: map[string]*MessageRef{}}, store.load(baseEffect("slack-handle:alice")), "nothing applied")

	own := &Refs{Conversation: dmAlice, Messages: map[string]*MessageRef{subjA: {TS: "1", State: MessageResolved}, subjB: {TS: "2", State: MessageOpen}}}
	store.save(e.ID, own)
	own.Messages[subjB].State = MessageResolved
	got := store.load(e)
	assert.Equal(t, map[string]string{subjA: MessageResolved, subjB: MessageOpen}, states(got), "what this process wrote, copied on save")
	got.Messages[subjB].State = MessageResolved
	assert.Equal(t, MessageOpen, store.load(e).Messages[subjB].State, "copied on load")

	assert.True(t, store.has(e.ID))
	store.forget(e.ID)
	assert.False(t, store.has(e.ID))
	assert.Equal(t, map[string]string{subjA: MessageOpen}, states(store.load(e)), "back to the applied refs")
}
