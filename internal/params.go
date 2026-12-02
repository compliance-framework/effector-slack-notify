package internal

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/compliance-framework/agent/effector"
	"github.com/compliance-framework/agent/effector/proto"
)

// Layouts and styles (rule parameters `layout` and `on.activated.style`).
const (
	LayoutShort    = "short"
	LayoutDetailed = "detailed"

	StyleNeutral = "neutral"
	StyleGood    = "good"
	StyleBad     = "bad"
	StyleWarning = "warning"
)

// styleMarkers is the open message's marker per style.
var styleMarkers = map[string]string{
	StyleNeutral: ":white_circle:",
	StyleGood:    ":large_green_circle:",
	StyleBad:     ":red_circle:",
	StyleWarning: ":large_yellow_circle:",
}

// Params are the notify capability's rule parameters (params_schema), as the agent sends
// them in EffectRequest.params: schema defaults < operator defaults < rule params, with the
// operator's locks applied. Keys the request doesn't set (an older agent) keep the defaults.
type Params struct {
	Layout     string   `json:"layout"`
	ShowLabels bool     `json:"show_labels"`
	On         OnParams `json:"on"`
}

// OnParams are the per-transition parameters (the `on.<transition>` convention): each holds
// everything the plugin does on that transition.
type OnParams struct {
	Activated ActivatedParams `json:"activated"`
	Repeated  ReplyParams     `json:"repeated"`
	Finished  ReplyParams     `json:"finished"`
	Cleared   struct {
		Resolve bool   `json:"resolve"`
		Reply   bool   `json:"reply"`
		Text    string `json:"text"`
	} `json:"cleared"`
	Occurred struct {
		Text string `json:"text"`
	} `json:"occurred"`
}

// ActivatedParams word the message posted for each subject that enters (and kept up to date
// while it matches). There's no switch: posting it is what the action does, and replies need
// it as their thread.
type ActivatedParams struct {
	Style string `json:"style"`
	Title string `json:"title"`
	Text  string `json:"text"`
}

// ReplyParams switch a thread reply on or off and word it.
type ReplyParams struct {
	Reply bool   `json:"reply"`
	Text  string `json:"text"`
}

// Default wording: neutral, since a match isn't necessarily bad.
const (
	defaultTitle        = "{{.Rule}}"
	defaultText         = "{{.Subject.Title}}"
	defaultRepeatedText = "Reminder {{.RepeatCount}}{{if .MaxRepeats}} of {{.MaxRepeats}}{{end}}: still matching."
	defaultFinishedText = "Reminder {{.RepeatCount}} of {{.MaxRepeats}}. No more reminders."
	defaultClearedText  = "No longer matching."
	defaultOccurredText = "{{.Rule}}: {{.Subject.Title}}"
	defaultLayout       = LayoutDetailed
	defaultStyle        = StyleNeutral
	defaultShowLabels   = true
)

// DefaultParams returns the schema's defaults.
func DefaultParams() *Params {
	p := &Params{Layout: defaultLayout, ShowLabels: defaultShowLabels}
	p.On.Activated = ActivatedParams{Style: defaultStyle, Title: defaultTitle, Text: defaultText}
	p.On.Repeated = ReplyParams{Reply: true, Text: defaultRepeatedText}
	p.On.Finished = ReplyParams{Reply: true, Text: defaultFinishedText}
	p.On.Cleared.Resolve, p.On.Cleared.Reply, p.On.Cleared.Text = true, true, defaultClearedText
	p.On.Occurred.Text = defaultOccurredText
	return p
}

// ParseParams decodes the request's effective parameters over the defaults and checks the
// enums (the agent validated them against the schema; this guards against an agent that
// didn't).
func ParseParams(req *proto.EffectRequest) (*Params, error) {
	p := DefaultParams()
	if err := effector.DecodeParams(req, p); err != nil {
		return nil, fmt.Errorf("invalid params: %w", err)
	}
	var errs []string
	if p.Layout != LayoutShort && p.Layout != LayoutDetailed {
		errs = append(errs, fmt.Sprintf("layout: must be %q or %q", LayoutShort, LayoutDetailed))
	}
	if _, ok := styleMarkers[p.On.Activated.Style]; !ok {
		errs = append(errs, fmt.Sprintf("on.activated.style: must be one of %s", strings.Join(styles, ", ")))
	}
	if len(errs) > 0 {
		return nil, fmt.Errorf("invalid params: %s", strings.Join(errs, "; "))
	}
	return p, nil
}

func (p *Params) marker() string { return styleMarkers[p.On.Activated.Style] }

var styles = []string{StyleNeutral, StyleGood, StyleBad, StyleWarning}

// templateVariables are the standard template variables (action-parameters.md, Templates).
var templateVariables = []map[string]string{
	{"name": ".Rule", "description": "The rule's name"},
	{"name": ".Transition", "description": "The delivery's transition: activated, updated, repeated, finished, redelivered, cleared, disabled, removed or occurred"},
	{"name": ".RepeatCount", "description": "The effect's repeat count"},
	{"name": ".MaxRepeats", "description": "The rule action's max_repeats (0 when unset)"},
	{"name": ".Subject.Title", "description": "The subject's title"},
	{"name": ".Subject.Status", "description": "The subject's status (the evidence status)"},
	{"name": ".Subject.URL", "description": "The subject's page in CCF"},
	{"name": ".Subject.Labels", "description": `The subject's labels, e.g. {{index .Subject.Labels "owner"}}`},
	{"name": ".Subject.MatchedSince", "description": "When the subject started matching (RFC 3339)"},
	{"name": ".Target", "description": "The target identity, e.g. slack-channel:#alerts"},
}

// paramsSchema is the notify capability's params_schema, inside the subset the API's
// pkg/effector/params accepts. Each on.<transition> object is one panel in the rule builder,
// holding everything done on that transition; x-ccf-order keeps switches before their text.
var paramsSchema = mustMarshal(object("", "", []string{"layout", "show_labels", "on"}, map[string]any{
	"layout": enumField("Layout", "One line per subject (short), or status, labels and links (detailed). Applies to every message",
		defaultLayout, LayoutShort, LayoutDetailed),
	"show_labels": boolField("Show labels",
		"List the subject's labels (detailed layout)", defaultShowLabels),
	"on": object("What happens in Slack", "What the action does at each step of the rule",
		[]string{"activated", "repeated", "finished", "cleared", "occurred"}, map[string]any{
			"activated": object("When it fires",
				"Posts one message per subject that starts matching, and keeps it up to date while it matches",
				[]string{"style", "title", "text"}, map[string]any{
					"style": enumField("Style", "The message's marker: neutral ⚪, good 🟢, bad 🔴, warning 🟡",
						defaultStyle, styles...),
					"title": templateField("Title", "The message title", defaultTitle),
					"text":  templateField("Text", "The message for each subject, while it matches", defaultText),
				}),
			"repeated": object("On each reminder",
				"On each repeat, replies in the thread of every open message",
				[]string{"reply", "text"}, replyProps("Reply in each open message's thread on a repeat", defaultRepeatedText)),
			"finished": object("On the last reminder",
				"On the last repeat, replies in the thread of every open message",
				[]string{"reply", "text"}, replyProps("Reply in each open message's thread on the last repeat", defaultFinishedText)),
			"cleared": object("When it clears",
				"When a subject stops matching (or the rule clears), marks its message resolved and replies in its thread",
				[]string{"resolve", "reply", "text"}, map[string]any{
					"resolve": boolField("Resolve", "Edit the subject's message to resolved (strikes the text, adds ✅)", true),
					"reply":   boolField("Reply", "Also reply in its thread", true),
					"text":    dependsOn(templateField("Reply text", "The reply", defaultClearedText), "reply"),
				}),
			"occurred": object("When an event happens",
				"Event rules: posts one message per event",
				[]string{"text"}, map[string]any{
					"text": templateField("Text", "The message posted for the event", defaultOccurredText),
				}),
		}),
}))

// replyProps are a reply switch and its text, shown only while the switch is on.
func replyProps(description, defaultText string) map[string]any {
	return map[string]any{
		"reply": boolField("Reply", description, true),
		"text":  dependsOn(templateField("Reply text", "The reply", defaultText), "reply"),
	}
}

func object(title, description string, order []string, props map[string]any) map[string]any {
	m := map[string]any{"type": "object", "additionalProperties": false, "properties": props, "x-ccf-order": order}
	if title != "" {
		m["title"] = title
	}
	if description != "" {
		m["description"] = description
	}
	return m
}

func enumField(title, description, def string, values ...string) map[string]any {
	return map[string]any{"type": "string", "title": title, "description": description, "enum": values, "default": def}
}

func boolField(title, description string, def bool) map[string]any {
	return map[string]any{"type": "boolean", "title": title, "description": description, "default": def}
}

func templateField(title, description, def string) map[string]any {
	return map[string]any{
		"type": "string", "format": "template", "title": title,
		"description": description + " (Go text/template)",
		"default":     def, "x-ccf-variables": templateVariables,
	}
}

// dependsOn shows field only while its sibling boolean toggle is on (x-ccf-depends-on).
func dependsOn(field map[string]any, toggle string) map[string]any {
	field["x-ccf-depends-on"] = toggle
	return field
}

func mustMarshal(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}
