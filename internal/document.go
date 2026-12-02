package internal

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Transitions of an effect (wire-interface.md, "The effect document").
const (
	TransitionActivated   = "activated"
	TransitionUpdated     = "updated"
	TransitionRepeated    = "repeated"
	TransitionFinished    = "finished"
	TransitionRedelivered = "redelivered"
	TransitionCleared     = "cleared"
	TransitionDisabled    = "disabled"
	TransitionRemoved     = "removed"
	TransitionOccurred    = "occurred"
)

// States of an effect.
const (
	StateActive   = "active"
	StateFinished = "finished"
	StateInactive = "inactive"
	StateOccurred = "occurred"
)

// Effect is the effect object the API sends: the value under "effect" in a webhook body, and
// each item of GET /api/agent/effects. EffectRequest.effect_document carries it as JSON.
type Effect struct {
	ID          string `json:"id"`
	Generation  uint64 `json:"generation"`
	Transition  string `json:"transition"`
	State       string `json:"state"`
	ActiveSince string `json:"active-since,omitempty"`
	// RepeatCount says which repeat a "repeated" transition is.
	RepeatCount int `json:"repeat-count,omitempty"`
	// MaxRepeats is a fallback for the rule action's max_repeats at the top level of the
	// document; the API sends it as action.max-repeats (Action.MaxRepeats), which wins.
	MaxRepeats int `json:"max-repeats,omitempty"`

	Rule       Rule              `json:"rule"`
	Action     Action            `json:"action"`
	Target     Target            `json:"target"`
	Trigger    Trigger           `json:"trigger"`
	Exceptions []json.RawMessage `json:"exceptions,omitempty"`
	Applied    *Applied          `json:"applied,omitempty"`
	Links      EffectLinks       `json:"links"`
}

// Rule is the rule that produced the effect.
type Rule struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Kind string `json:"kind"`
}

// Action is the rule action and the effector action it runs.
type Action struct {
	RuleActionID   string `json:"rule-action-id"`
	EffectorAction string `json:"effector-action"`
	Effect         string `json:"effect"`
	MaxRepeats     int    `json:"max-repeats,omitempty"`
}

// Target is the effect's target identity, split into scheme and value.
type Target struct {
	Identity string `json:"identity"`
	Scheme   string `json:"scheme"`
	Value    string `json:"value"`
}

// Trigger is what caused the effect.
type Trigger struct {
	Source   string    `json:"source"`
	Subjects []Subject `json:"subjects"`
	Changes  Changes   `json:"changes"`
	Event    *Event    `json:"event,omitempty"`
}

// Subject is one subject (an evidence stream) that entered the effect.
type Subject struct {
	ID           string          `json:"id"`
	Title        string          `json:"title"`
	MatchedSince string          `json:"matched-since,omitempty"`
	EnteredAt    string          `json:"entered-at,omitempty"`
	URL          string          `json:"url,omitempty"`
	Document     json.RawMessage `json:"document,omitempty"`
}

// Changes lists the subject IDs that entered or left with this generation.
type Changes struct {
	Entered []string `json:"entered"`
	Left    []string `json:"left"`
}

// Event is the event of an event rule.
type Event struct {
	Type       string          `json:"type"`
	OccurredAt string          `json:"occurred-at,omitempty"`
	Document   json.RawMessage `json:"document,omitempty"`
}

// Applied is what the agent last reported for the effect.
type Applied struct {
	Generation uint64         `json:"generation"`
	Status     string         `json:"status"`
	Links      []AppliedLink  `json:"links,omitempty"`
	Refs       map[string]any `json:"refs,omitempty"`
}

// AppliedLink is a link reported earlier.
type AppliedLink struct {
	Rel   string `json:"rel"`
	Href  string `json:"href"`
	Title string `json:"title,omitempty"`
}

// EffectLinks are the effect's links in CCF.
type EffectLinks struct {
	UI string `json:"ui,omitempty"`
}

// subjectDocument is the part of an evidence subject document the plugin renders.
type subjectDocument struct {
	Status string            `json:"status"`
	Labels map[string]string `json:"labels"`
}

// ParseEffect decodes an effect document. It accepts the effect object itself and, for
// robustness, a whole webhook body ({"type": ..., "effect": {...}}).
func ParseEffect(raw []byte) (*Effect, error) {
	if len(raw) == 0 {
		return nil, errors.New("empty effect document")
	}
	var wrapper struct {
		Effect json.RawMessage `json:"effect"`
	}
	if err := json.Unmarshal(raw, &wrapper); err == nil && len(wrapper.Effect) > 0 && wrapper.Effect[0] == '{' {
		raw = wrapper.Effect
	}
	var eff Effect
	if err := json.Unmarshal(raw, &eff); err != nil {
		return nil, fmt.Errorf("decode effect document: %w", err)
	}
	if eff.ID == "" {
		return nil, errors.New("effect document has no id")
	}
	return &eff, nil
}

// maxRepeats returns the rule action's max_repeats: action.max-repeats, else a top-level
// max-repeats, else 0 (unknown).
func (e *Effect) maxRepeats() int {
	if e.Action.MaxRepeats > 0 {
		return e.Action.MaxRepeats
	}
	return e.MaxRepeats
}

// appliedPermalinks maps the title of each message link the API sent back (applied.links,
// rel message, without the " (resolved)" suffix) to its href, for titles that appear once.
func (e *Effect) appliedPermalinks() map[string]string {
	out := map[string]string{}
	if e.Applied == nil {
		return out
	}
	seen := map[string]int{}
	for _, l := range e.Applied.Links {
		if l.Rel != "message" {
			continue
		}
		title := strings.TrimSuffix(l.Title, " (resolved)")
		seen[title]++
		out[title] = l.Href
	}
	for title, n := range seen {
		if n > 1 {
			delete(out, title)
		}
	}
	return out
}

// subject returns the listed subject with id, if any.
func (e *Effect) subject(id string) (Subject, bool) {
	for _, s := range e.Trigger.Subjects {
		if s.ID == id {
			return s, true
		}
	}
	return Subject{}, false
}

func (s Subject) document() subjectDocument {
	var d subjectDocument
	if len(s.Document) > 0 {
		_ = json.Unmarshal(s.Document, &d)
	}
	return d
}

func (s Subject) displayTitle() string {
	if s.Title != "" {
		return s.Title
	}
	return s.ID
}
