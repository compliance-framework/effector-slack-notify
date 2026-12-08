package internal

import (
	"errors"
	"fmt"
	"strings"
	"text/template"
	"text/template/parse"
)

// maxRendered caps a rendered template, in characters; longer output is cut with "…".
const maxRendered = 3000

// templateData is what a template sees (action-parameters.md, Templates).
type templateData struct {
	Rule        string
	Transition  string
	RepeatCount int
	MaxRepeats  int
	Subject     templateSubject
	Target      string
}

type templateSubject struct {
	Title        string
	Status       string
	URL          string
	Labels       map[string]string
	MatchedSince string
}

// escaped returns d with every value escaped for Slack mrkdwn, so a subject title can't
// inject links or mentions into a mrkdwn field. URLs are left as they are.
func (d templateData) escaped() templateData {
	d.Rule, d.Transition, d.Target = esc(d.Rule), esc(d.Transition), esc(d.Target)
	d.Subject.Title, d.Subject.Status, d.Subject.MatchedSince = esc(d.Subject.Title), esc(d.Subject.Status), esc(d.Subject.MatchedSince)
	if d.Subject.Labels != nil {
		labels := make(map[string]string, len(d.Subject.Labels))
		for k, v := range d.Subject.Labels {
			labels[esc(k)] = esc(v)
		}
		d.Subject.Labels = labels
	}
	return d
}

// templateFuncs are the only functions a template gets besides text/template's builtins:
// pure string helpers. printf replaces the builtin to refuse huge widths.
var templateFuncs = template.FuncMap{
	"upper":  strings.ToUpper,
	"lower":  strings.ToLower,
	"trim":   strings.TrimSpace,
	"join":   func(sep string, elems []string) string { return strings.Join(elems, sep) },
	"printf": safePrintf,
	"default": func(def string, v any) string {
		if s := fmt.Sprint(v); v != nil && s != "" && s != "0" {
			return s
		}
		return def
	},
}

// errPrintfFormat refuses printf formats that could build huge strings.
var errPrintfFormat = errors.New("printf: widths and precisions are limited to 3 digits, and can't be computed (*) or use argument indexes ([n])")

// safePrintf is fmt.Sprintf for formats whose widths and precisions are literal and at most
// 3 digits: a computed width (`*`) or an argument index (`[n]`, which also lets `*` take any
// argument) is refused, so a template can't make fmt pad to a million characters.
func safePrintf(format string, args ...any) (string, error) {
	if err := checkPrintfFormat(format); err != nil {
		return "", err
	}
	return fmt.Sprintf(format, args...), nil
}

func checkPrintfFormat(format string) error {
	for i := 0; i < len(format); i++ {
		if format[i] != '%' {
			continue
		}
		i++
		for i < len(format) && strings.IndexByte("-+# 0", format[i]) >= 0 {
			i++
		}
		digits := 0
		for i < len(format) && format[i] >= '0' && format[i] <= '9' {
			i++
			digits++
		}
		if i < len(format) && format[i] == '.' {
			i++
			precision := 0
			for i < len(format) && format[i] >= '0' && format[i] <= '9' {
				i++
				precision++
			}
			digits = max(digits, precision)
		}
		if digits > 3 {
			return errPrintfFormat
		}
		// i is at the verb (or '%' for "%%"): anything computed or indexed is refused.
		if i < len(format) && (format[i] == '*' || format[i] == '[') {
			return errPrintfFormat
		}
	}
	return nil
}

// textTemplates are a call's parsed templates, keyed by parameter path.
type textTemplates map[string]*template.Template

// Parameter paths of the template fields.
const (
	tplTitle    = "on.activated.title"
	tplText     = "on.activated.text"
	tplRepeated = "on.repeated.text"
	tplFinished = "on.finished.text"
	tplCleared  = "on.cleared.text"
	tplOccurred = "on.occurred.text"
)

// parseTemplates parses every template parameter once per call. A template that doesn't
// parse, or uses a construct the plugin refuses, fails the call.
func parseTemplates(p *Params) (textTemplates, error) {
	out := textTemplates{}
	for path, src := range map[string]string{
		tplTitle: p.On.Activated.Title, tplText: p.On.Activated.Text,
		tplRepeated: p.On.Repeated.Text, tplFinished: p.On.Finished.Text,
		tplCleared: p.On.Cleared.Text, tplOccurred: p.On.Occurred.Text,
	} {
		t, err := template.New(path).Option("missingkey=zero").Funcs(templateFuncs).Parse(src)
		if err != nil {
			return nil, fmt.Errorf("params %s: %w", path, err)
		}
		if err := checkTemplate(t); err != nil {
			return nil, fmt.Errorf("params %s: %w", path, err)
		}
		out[path] = t
	}
	return out, nil
}

// checkTemplate refuses what could make rendering unbounded: defined templates (recursion)
// and ranges, except one level over .Subject.Labels.
func checkTemplate(t *template.Template) error {
	if len(t.Templates()) > 1 {
		return errors.New("define, block and template aren't supported")
	}
	if t.Tree == nil {
		return nil
	}
	return checkNodes(t.Root, 0)
}

func checkNodes(list *parse.ListNode, ranges int) error {
	if list == nil {
		return nil
	}
	for _, n := range list.Nodes {
		switch n := n.(type) {
		case *parse.TemplateNode:
			return errors.New("define, block and template aren't supported")
		case *parse.RangeNode:
			if ranges > 0 {
				return errors.New("range can't be nested")
			}
			if !rangesOverLabels(n.Pipe) {
				return errors.New("range is only supported over .Subject.Labels")
			}
			if err := checkBranch(&n.BranchNode, ranges+1); err != nil {
				return err
			}
		case *parse.IfNode:
			if err := checkBranch(&n.BranchNode, ranges); err != nil {
				return err
			}
		case *parse.WithNode:
			if err := checkBranch(&n.BranchNode, ranges); err != nil {
				return err
			}
		case *parse.ListNode:
			if err := checkNodes(n, ranges); err != nil {
				return err
			}
		}
	}
	return nil
}

func checkBranch(b *parse.BranchNode, ranges int) error {
	if err := checkNodes(b.List, ranges); err != nil {
		return err
	}
	return checkNodes(b.ElseList, ranges)
}

func rangesOverLabels(pipe *parse.PipeNode) bool {
	if pipe == nil || len(pipe.Cmds) != 1 || len(pipe.Cmds[0].Args) != 1 {
		return false
	}
	switch a := pipe.Cmds[0].Args[0].(type) {
	case *parse.FieldNode:
		return strings.Join(a.Ident, ".") == "Subject.Labels"
	case *parse.VariableNode:
		return strings.Join(a.Ident, ".") == "$.Subject.Labels"
	}
	return false
}

// errOutputFull stops a template that writes more than the cap.
var errOutputFull = errors.New("template output is too long")

type cappedWriter struct {
	b   strings.Builder
	max int
}

func (w *cappedWriter) Write(p []byte) (int, error) {
	if room := w.max - w.b.Len(); len(p) > room {
		w.b.Write(p[:room])
		return room, errOutputFull
	}
	return w.b.Write(p)
}

// execute renders a template; mrkdwn escapes the data for a Slack mrkdwn field. Output past
// maxRendered characters is cut with "…".
func (ts textTemplates) execute(path string, d templateData, mrkdwn bool) (string, error) {
	t, ok := ts[path]
	if !ok {
		return "", fmt.Errorf("params %s: no such template", path)
	}
	if mrkdwn {
		d = d.escaped()
	}
	// A rune is at most 4 bytes: stop writing well past the cap, then cut by characters.
	w := &cappedWriter{max: maxRendered*4 + 4}
	if err := t.Execute(w, d); err != nil && !errors.Is(err, errOutputFull) {
		return "", fmt.Errorf("params %s: %w", path, err)
	}
	return strings.TrimSpace(truncate(w.b.String(), maxRendered)), nil
}

// data is the template data for a message about s.
func data(eff *Effect, s Subject) templateData {
	doc := s.document()
	d := templateData{
		Rule:        eff.Rule.Name,
		Transition:  eff.Transition,
		RepeatCount: eff.RepeatCount,
		MaxRepeats:  eff.maxRepeats(),
		Target:      eff.Target.Identity,
		Subject: templateSubject{
			Title:        s.displayTitle(),
			Status:       doc.Status,
			URL:          s.URL,
			Labels:       doc.Labels,
			MatchedSince: s.MatchedSince,
		},
	}
	if d.Subject.Labels == nil {
		d.Subject.Labels = map[string]string{}
	}
	if eff.Transition == TransitionFinished {
		// The API delivers the last repeat as finished (repeat-count = max-repeats); fill
		// in whichever is missing.
		switch {
		case d.RepeatCount <= 0:
			d.RepeatCount = d.MaxRepeats
		case d.MaxRepeats <= 0:
			d.MaxRepeats = d.RepeatCount
		}
	}
	return d
}

// esc escapes Slack mrkdwn control characters.
func esc(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

// truncate cuts s to at most n characters, the last one "…".
func truncate(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	if n <= 0 {
		return ""
	}
	return string(r[:n-1]) + "…"
}
