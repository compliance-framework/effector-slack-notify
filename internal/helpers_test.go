package internal

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/compliance-framework/agent/effector/proto"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/structpb"
)

// Shared test fixtures: three subjects (evidence streams) and Alice's DM.
const (
	subjA   = "4d1a0000-aaaa"
	subjB   = "4d1a0000-bbbb"
	subjC   = "4d1a0000-cccc"
	dmAlice = "D0ALICE0001"
)

func subject(id, title string, labels map[string]string) Subject {
	doc, _ := json.Marshal(map[string]any{"status": "not-satisfied", "labels": labels})
	return Subject{
		ID: id, Title: title,
		MatchedSince: "2026-11-30T08:40:00Z", EnteredAt: "2026-11-30T09:12:00Z",
		URL:      "https://ccf.acme/evidence/" + id,
		Document: doc,
	}
}

func baseEffect(target string, subjects ...Subject) *Effect {
	scheme, value, _ := strings.Cut(target, ":")
	return &Effect{
		ID: "eff_7f3c", Generation: 1, Transition: TransitionActivated, State: StateActive,
		Rule:    Rule{ID: "rul_19a2", Name: "Evidence must pass", Kind: "state"},
		Action:  Action{RuleActionID: "act_55d1", EffectorAction: "notify-owner", Effect: "notify"},
		Target:  Target{Identity: target, Scheme: scheme, Value: value},
		Trigger: Trigger{Source: "evidence", Subjects: subjects},
		Links:   EffectLinks{UI: "https://ccf.acme/rules/rul_19a2/effects/eff_7f3c"},
	}
}

// withRefs sets the effect's applied refs, as the API sends them back.
func withRefs(eff *Effect, conv string, msgs map[string]*MessageRef) *Effect {
	b, _ := json.Marshal(Refs{Conversation: conv, Messages: msgs})
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	eff.Applied = &Applied{Generation: eff.Generation - 1, Status: "applied", Refs: m}
	return eff
}

func states(r *Refs) map[string]string {
	out := map[string]string{}
	for k, m := range r.Messages {
		out[k] = m.State
	}
	return out
}

// withParams sets the request's effective params, as the agent sends them.
func withParams(t *testing.T, req *proto.EffectRequest, params map[string]any) *proto.EffectRequest {
	t.Helper()
	s, err := structpb.NewStruct(params)
	require.NoError(t, err)
	req.Params = s
	return req
}
