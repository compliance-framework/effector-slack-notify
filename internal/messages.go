package internal

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/slack-go/slack"
)

// message is a rendered Slack message: the notification fallback text and its blocks.
type message struct {
	Text   string
	Blocks []slack.Block
}

// digest identifies the rendered content, so unchanged messages aren't edited.
func (m message) digest() string {
	b, _ := json.Marshal(struct {
		Text   string
		Blocks []slack.Block
	}{m.Text, m.Blocks})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

// renderer renders a call's messages from its rule parameters and parsed templates.
type renderer struct {
	params   *Params
	tpl      textTemplates
	mentions []string // channel posts only
}

// newRenderer parses p's templates; channel posts mention cfg's groups.
func newRenderer(p *Params, cfg *ActionConfig, channel bool) (*renderer, error) {
	tpl, err := parseTemplates(p)
	if err != nil {
		return nil, err
	}
	rd := &renderer{params: p, tpl: tpl}
	if channel {
		rd.mentions = cfg.Mention
	}
	return rd, nil
}

// streamView is what a message about one subject (evidence stream) shows.
type streamView struct {
	Layout       string
	Marker       string
	Title        string // plain text
	Text         string // mrkdwn
	SubjectTitle string
	SubjectURL   string
	Status       string
	MatchedSince string
	Labels       map[string]string // nil unless shown
	EffectURL    string
	Mentions     []string
	Resolved     bool
	Reason       string // why it was resolved
}

// title renders the title template; an empty title falls back to a fixed one (Slack needs
// one).
func (rd *renderer) title(d templateData) (string, error) {
	title, err := rd.tpl.execute(tplTitle, d, false)
	if err != nil {
		return "", err
	}
	if title == "" {
		title = "CCF notification"
	}
	return title, nil
}

// open renders the message of a matching subject.
func (rd *renderer) open(eff *Effect, s Subject) (message, error) {
	d := data(eff, s)
	title, err := rd.title(d)
	if err != nil {
		return message{}, err
	}
	text, err := rd.tpl.execute(tplText, d, true)
	if err != nil {
		return message{}, err
	}
	v := streamView{
		Layout:       rd.params.Layout,
		Marker:       rd.params.marker(),
		Title:        title,
		Text:         text,
		SubjectTitle: s.displayTitle(),
		SubjectURL:   s.URL,
		Status:       d.Subject.Status,
		MatchedSince: s.MatchedSince,
		EffectURL:    eff.Links.UI,
		Mentions:     rd.mentions,
	}
	if v.Status == "" {
		v.Status = "matching"
	}
	if rd.params.ShowLabels {
		v.Labels = publicLabels(d.Subject.Labels)
	}
	return v.render(), nil
}

// resolved renders a resolved message. The subject may no longer be listed (a cleared
// effect), so it falls back to what refs remember.
func (rd *renderer) resolved(eff *Effect, key string, ref *MessageRef, reason string) (message, error) {
	s, listed := eff.subject(key)
	if !listed {
		s = Subject{ID: key, Title: ref.Title, URL: ref.URL}
	}
	d := data(eff, s)
	title, err := rd.title(d)
	if err != nil {
		return message{}, err
	}
	text, err := rd.tpl.execute(tplText, d, true)
	if err != nil {
		return message{}, err
	}
	v := streamView{
		Layout:       rd.params.Layout,
		Marker:       ":white_check_mark:",
		Title:        title,
		Text:         text,
		SubjectTitle: s.displayTitle(),
		SubjectURL:   s.URL,
		EffectURL:    eff.Links.UI,
		Resolved:     true,
		Reason:       reason,
	}
	if rd.params.ShowLabels && listed {
		v.Labels = publicLabels(d.Subject.Labels)
	}
	return v.render(), nil
}

// reply renders a thread reply's template (on.<transition>.text) for s.
func (rd *renderer) reply(path string, eff *Effect, s Subject) (string, error) {
	return rd.tpl.execute(path, data(eff, s), true)
}

func (v streamView) render() message {
	if v.Layout == LayoutShort {
		return renderShort(v)
	}
	return renderDetailed(v)
}

// fallback is the notification text. Title and SubjectTitle are plain text (a subject title
// may hold "<!channel>"), so they're escaped like everything else Slack parses as mrkdwn.
func (v streamView) fallback() string {
	if v.Resolved {
		return fmt.Sprintf("%s: %s is no longer matching", esc(v.Title), esc(v.SubjectTitle))
	}
	if v.Text == "" {
		return esc(v.Title)
	}
	return fmt.Sprintf("%s: %s", esc(v.Title), v.Text)
}

// body is the marker and the text, struck through once resolved.
func (v streamView) body() string {
	text := v.Text
	if v.Resolved {
		text = strike(text)
	}
	if text == "" {
		return v.Marker
	}
	return v.Marker + " " + text
}

func (v streamView) resolvedStatus() string {
	s := "No longer matching"
	if v.Reason != "" {
		s += ": " + esc(v.Reason)
	}
	return s
}

func renderShort(v streamView) message {
	var head strings.Builder
	if !v.Resolved {
		head.WriteString(mentionLine(v.Mentions))
	}
	fmt.Fprintf(&head, "%s *%s*", v.Marker, esc(truncate(v.Title, maxTitleLen)))
	text := v.Text
	if v.Resolved {
		text = strike(text)
	}
	var b strings.Builder
	if v.Resolved {
		fmt.Fprintf(&b, " · %s", v.resolvedStatus())
	} else {
		fmt.Fprintf(&b, " · *%s*", esc(v.Status))
		if v.MatchedSince != "" {
			fmt.Fprintf(&b, " since %s", slackDate(v.MatchedSince))
		}
	}
	if v.SubjectURL != "" {
		fmt.Fprintf(&b, " · %s", link(v.SubjectURL, "evidence"))
	}
	if v.EffectURL != "" {
		fmt.Fprintf(&b, " · %s", link(v.EffectURL, "effect"))
	}
	sep := ""
	if text != "" {
		sep = " · "
	}
	return message{
		Text:   v.fallback(),
		Blocks: []slack.Block{slack.NewSectionBlock(mrkdwn(fitSection(head.String()+sep, text, b.String())), nil, nil)},
	}
}

func renderDetailed(v streamView) message {
	blocks := []slack.Block{
		slack.NewHeaderBlock(slack.NewTextBlockObject(slack.PlainTextType, truncate(v.Title, maxTitleLen), true, false)),
	}
	text := v.body()
	var fields []*slack.TextBlockObject
	if v.Resolved {
		fields = append(fields, mrkdwn("*Status*\n"+v.resolvedStatus()))
	} else {
		text = mentionLine(v.Mentions) + text
		fields = append(fields, mrkdwn("*Status*\n"+esc(v.Status)))
		if v.MatchedSince != "" {
			fields = append(fields, mrkdwn("*Matching since*\n"+slackDate(v.MatchedSince)))
		}
	}
	blocks = append(blocks, slack.NewSectionBlock(mrkdwn(fitSection("", text, "")), fields, nil))
	if len(v.Labels) > 0 {
		keys := make([]string, 0, len(v.Labels))
		for k := range v.Labels {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("`%s: %s`", esc(k), esc(v.Labels[k])))
		}
		blocks = append(blocks, slack.NewContextBlock("", mrkdwn(truncate(strings.Join(parts, "  "), 2900))))
	}
	var links []string
	if v.SubjectURL != "" {
		links = append(links, link(v.SubjectURL, "View evidence"))
	}
	if v.EffectURL != "" {
		links = append(links, link(v.EffectURL, "View effect in CCF"))
	}
	if len(links) > 0 {
		blocks = append(blocks, slack.NewContextBlock("", mrkdwn(strings.Join(links, " · "))))
	}
	return message{Text: v.fallback(), Blocks: blocks}
}

// event renders the one message of an occurred (event rule) effect: on.occurred.text, with
// the first listed subject as .Subject.
func (rd *renderer) event(eff *Effect) (message, error) {
	var s Subject
	if len(eff.Trigger.Subjects) > 0 {
		s = eff.Trigger.Subjects[0]
	}
	text, err := rd.tpl.execute(tplOccurred, data(eff, s), true)
	if err != nil {
		return message{}, err
	}
	eventType := "event"
	occurred := ""
	if eff.Trigger.Event != nil {
		if eff.Trigger.Event.Type != "" {
			eventType = eff.Trigger.Event.Type
		}
		occurred = eff.Trigger.Event.OccurredAt
	}
	head := mentionLine(rd.mentions) + rd.params.marker()
	if text != "" {
		head += " "
	}
	fallback := text
	if fallback == "" {
		fallback = eventType
	}
	if rd.params.Layout == LayoutShort {
		tail := ""
		if eff.Links.UI != "" {
			tail = " · " + link(eff.Links.UI, "effect")
		}
		return message{Text: fallback, Blocks: []slack.Block{slack.NewSectionBlock(mrkdwn(fitSection(head, text, tail)), nil, nil)}}, nil
	}
	context := ":zap: " + esc(eventType)
	if occurred != "" {
		context += " at " + slackDate(occurred)
	}
	if eff.Links.UI != "" {
		context += " · " + link(eff.Links.UI, "View effect in CCF")
	}
	return message{Text: fallback, Blocks: []slack.Block{
		slack.NewSectionBlock(mrkdwn(fitSection(head, text, "")), nil, nil),
		slack.NewContextBlock("", mrkdwn(context)),
	}}, nil
}

// strike strikes through each non-empty line of mrkdwn text.
func strike(text string) string {
	lines := strings.Split(text, "\n")
	for i, l := range lines {
		if t := strings.TrimSpace(l); t != "" {
			lines[i] = "~" + t + "~"
		}
	}
	return strings.Join(lines, "\n")
}

// clearReason says why a cleared effect's messages were resolved.
func clearReason(transition string) string {
	switch transition {
	case TransitionDisabled:
		return "the rule was disabled"
	case TransitionRemoved:
		return "the rule action was removed"
	}
	return ""
}

// publicLabels drops system labels (names starting with "_").
func publicLabels(labels map[string]string) map[string]string {
	out := map[string]string{}
	for k, v := range labels {
		if !strings.HasPrefix(k, "_") {
			out[k] = v
		}
	}
	return out
}

func mentionLine(mentions []string) string {
	if len(mentions) == 0 {
		return ""
	}
	parts := make([]string, 0, len(mentions))
	for _, m := range mentions {
		switch {
		case m == "here" || m == "channel" || m == "everyone":
			parts = append(parts, "<!"+m+">")
		case mentionPattern.MatchString(m) && strings.HasPrefix(m, "S"):
			parts = append(parts, "<!subteam^"+m+">")
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return strings.Join(parts, " ") + "\n"
}

// mrkdwn is a verbatim mrkdwn text object: Slack doesn't auto-link URLs, #channels or
// @mentions in it, so evidence data like a title "@channel …" stays plain text. Links and
// mentions are only the explicit <…> markup the renderer writes (operator mentions, links,
// dates).
func mrkdwn(s string) *slack.TextBlockObject {
	return slack.NewTextBlockObject(slack.MarkdownType, s, false, true)
}

func link(url, text string) string {
	if url == "" {
		return esc(text)
	}
	return "<" + url + "|" + esc(text) + ">"
}

// slackDate renders an RFC 3339 timestamp in each reader's timezone, falling back to the
// raw value.
func slackDate(ts string) string {
	t, err := time.Parse(time.RFC3339, ts)
	if err != nil {
		return esc(ts)
	}
	return fmt.Sprintf("<!date^%d^{date_short_pretty} {time}|%s>", t.Unix(), t.UTC().Format("2006-01-02 15:04 UTC"))
}

// maxTitleLen is Slack's limit for header blocks.
const maxTitleLen = 150

// maxSectionText is Slack's limit for a section block's text; longer text fails the whole
// message with invalid_blocks.
const maxSectionText = 3000

// fitSection joins head, text and tail, cutting text so the result fits a section block.
// head and tail (mentions, markers, status, links) are kept whole.
func fitSection(head, text, tail string) string {
	room := maxSectionText - len([]rune(head)) - len([]rune(tail))
	return head + truncate(text, max(room, 0)) + tail
}
