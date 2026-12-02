package internal

import (
	"testing"

	"github.com/compliance-framework/agent/effector"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// goneChannel is a conversation the fake Slack doesn't know: deleted, or from another
// workspace. Every call on it answers channel_not_found.
const goneChannel = "C0GONE00001"

// When Slack answers channel_not_found for the stored conversation and the target now
// resolves to a different one, the plugin drops the stored conversation with its messages and
// posts afresh, instead of failing on the same refs forever. When the target resolves to the
// same conversation, or can't be resolved (the bot was removed from a private channel), the
// refs are kept and the call fails.
func TestGoneConversationPostsAfresh(t *testing.T) {
	a, b := subject(subjA, "A", nil), subject(subjB, "B", nil)
	gone := func() map[string]*MessageRef {
		return map[string]*MessageRef{
			subjA: {TS: "1.000001", State: MessageOpen, Title: a.Title},
			subjB: {TS: "1.000002", State: MessageOpen, Title: b.Title},
		}
	}

	t.Run("an edit finds it gone: every subject is posted in the resolved conversation", func(t *testing.T) {
		f := newFakeSlack(t)
		p := newPlugin(t, f)
		e := withRefs(baseEffect("slack-handle:alice", a, b), goneChannel, gone())
		e.Generation, e.Transition = 5, TransitionRedelivered
		res := applyWith(t, p, e, nil, false)
		require.Equal(t, effector.StatusApplied, res.GetStatus(), res.GetMessage())
		refs := resultRefs(t, res)
		assert.Equal(t, dmAlice, refs.Conversation)
		assert.Equal(t, map[string]string{subjA: MessageOpen, subjB: MessageOpen}, states(refs))
		for _, m := range refs.Messages {
			assert.NotContains(t, []string{"1.000001", "1.000002"}, m.TS, "new messages")
		}
		require.Len(t, f.topLevelPosts(), 2)
		for _, m := range f.topLevelPosts() {
			assert.Equal(t, dmAlice, m.Channel)
		}
		assert.Equal(t, 1, f.callCount("chat.update"), "one failed edit, then posts")

		// The next delivery starts from the new refs: nothing is posted again.
		e2 := withRefs(baseEffect("slack-handle:alice", a, b), dmAlice, refs.Messages)
		e2.Generation, e2.Transition = 6, TransitionUpdated
		res = applyWith(t, newPlugin(t, f), e2, nil, false)
		require.Equal(t, effector.StatusApplied, res.GetStatus(), res.GetMessage())
		assert.Len(t, f.topLevelPosts(), 2)
	})

	t.Run("a reminder finds it gone: posted afresh, then reminded in the new threads", func(t *testing.T) {
		f := newFakeSlack(t)
		e := baseEffect("slack-handle:alice", a, b)
		e.Generation, e.Transition, e.RepeatCount, e.MaxRepeats = 5, TransitionRepeated, 2, 3
		msgs := gone()
		for _, s := range []Subject{a, b} {
			msgs[s.ID].Digest = openDigest(t, e, s)
		}
		e = withRefs(e, goneChannel, msgs)
		res := applyWith(t, newPlugin(t, f), e, nil, false)
		require.Equal(t, effector.StatusApplied, res.GetStatus(), res.GetMessage())
		posts := f.topLevelPosts()
		require.Len(t, posts, 2)
		replies := f.replies()
		require.Len(t, replies, 2)
		threads := map[string]bool{posts[0].TS: true, posts[1].TS: true}
		for _, r := range replies {
			assert.Equal(t, dmAlice, r.Channel)
			assert.True(t, threads[r.ThreadTS], "replies in the new messages' threads")
			assert.Equal(t, "Reminder 2 of 3: still matching.", r.Text)
		}
		refs := resultRefs(t, res)
		assert.Equal(t, dmAlice, refs.Conversation)
		for _, m := range refs.Messages {
			assert.Equal(t, uint64(5), m.ReplyGeneration)
		}
	})

	t.Run("a clear finds it gone: the messages are dropped, nothing is posted", func(t *testing.T) {
		f := newFakeSlack(t)
		e := withRefs(baseEffect("slack-handle:alice"), goneChannel, gone())
		e.Generation, e.Transition, e.State = 5, TransitionCleared, StateInactive
		res := applyWith(t, newPlugin(t, f), e, nil, true)
		require.Equal(t, effector.StatusApplied, res.GetStatus(), res.GetMessage())
		assert.Empty(t, resultRefs(t, res).Messages)
		assert.Empty(t, f.topLevelPosts())
		assert.Empty(t, f.replies())
	})

	t.Run("a target that resolves to the same conversation keeps the refs and fails", func(t *testing.T) {
		f := newFakeSlack(t)
		e := withRefs(baseEffect("slack-channel:"+goneChannel, a), goneChannel, map[string]*MessageRef{
			subjA: {TS: "1.000001", State: MessageOpen},
		})
		e.Generation, e.Transition = 5, TransitionRedelivered
		res := applyWith(t, newPlugin(t, f), e, nil, false)
		assert.Equal(t, effector.StatusFailed, res.GetStatus())
		assert.Contains(t, res.GetMessage(), "Slack channel "+goneChannel+" not found (channel_not_found)")
		assert.Equal(t, 1, f.callCount("chat.update"))
		assert.Equal(t, 0, f.callCount("chat.postMessage"), "nothing posted afresh")
		refs := resultRefs(t, res)
		assert.Equal(t, goneChannel, refs.Conversation)
		assert.Equal(t, map[string]string{subjA: MessageOpen}, states(refs), "refs kept")
	})

	t.Run("a #name target that no longer resolves (bot removed) keeps the refs and fails", func(t *testing.T) {
		f := newFakeSlack(t)
		e := withRefs(baseEffect("slack-channel:#private-ops", a), goneChannel, map[string]*MessageRef{
			subjA: {TS: "1.000001", State: MessageOpen},
		})
		e.Generation, e.Transition = 5, TransitionRedelivered
		res := applyWith(t, newPlugin(t, f), e, nil, false)
		assert.Equal(t, effector.StatusFailed, res.GetStatus())
		assert.Contains(t, res.GetMessage(), "Slack channel "+goneChannel+" not found (channel_not_found)")
		assert.Equal(t, 1, f.callCount("conversations.list"), "the target was resolved again")
		assert.Equal(t, 0, f.callCount("chat.postMessage"))
		refs := resultRefs(t, res)
		assert.Equal(t, goneChannel, refs.Conversation)
		assert.Equal(t, map[string]string{subjA: MessageOpen}, states(refs), "refs kept")

		// Once the bot is back, the same refs are edited, not posted again.
		f.mu.Lock()
		f.channels["private-ops"] = goneChannel
		f.mu.Unlock()
		f.seed(goneChannel, "1.000001")
		res = applyWith(t, newPlugin(t, f), e, nil, false)
		require.Equal(t, effector.StatusApplied, res.GetStatus(), res.GetMessage())
		assert.Equal(t, 0, f.callCount("chat.postMessage"))
		assert.Equal(t, 2, f.callCount("chat.update"))
	})
}
