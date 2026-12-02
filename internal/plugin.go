// Package internal implements the slack-notify effector plugin: one Slack message per
// evidence stream (subject) per effect, posted, edited, threaded and resolved as the
// effect's transitions arrive.
package internal

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/compliance-framework/agent/effector"
	"github.com/compliance-framework/agent/effector/proto"
	"github.com/slack-go/slack"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Version is set at build time (-ldflags "-X .../internal.Version=...").
var Version = "dev"

const (
	pluginName = "slack-notify"
	effectType = "notify"
)

// Plugin is the slack-notify effector.
type Plugin struct {
	mu     sync.RWMutex
	cfg    *PluginConfig
	client *slack.Client
	dir    *directory
	helper effector.Helper

	refs *refStore
}

var _ effector.Effector = (*Plugin)(nil)

// New returns an unconfigured plugin.
func New() *Plugin {
	return &Plugin{refs: newRefStore()}
}

// Describe returns the manifest: one notify capability with four target schemes.
func (p *Plugin) Describe(context.Context) (*proto.Manifest, error) {
	schemes := make([]*proto.TargetScheme, 0, len(targetSchemes))
	for _, s := range targetSchemes {
		schemes = append(schemes, &proto.TargetScheme{
			Name:         s.name,
			ValuePattern: s.pattern,
			Description:  s.description,
			Example:      s.example,
		})
	}
	return &proto.Manifest{
		Name:               pluginName,
		Version:            Version,
		PluginConfigSchema: []byte(pluginConfigSchema),
		Capabilities: []*proto.Capability{{
			Effect:             effectType,
			DefaultOnClear:     "resolve",
			RuleKinds:          []string{"state", "event"},
			TargetSchemes:      schemes,
			ActionConfigSchema: []byte(actionConfigSchema),
			ParamsSchema:       paramsSchema,
			SupportsExceptions: false,
		}},
	}, nil
}

// Configure validates the plugin config and checks the token with auth.test.
func (p *Plugin) Configure(ctx context.Context, req *proto.ConfigureRequest, helper effector.Helper) (*proto.ConfigureResponse, error) {
	cfg, err := ParsePluginConfig(req.GetConfig().AsMap())
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	client := slack.New(cfg.BotToken, slack.OptionAPIURL(cfg.APIURL))
	if _, err := client.AuthTestContext(ctx); err != nil {
		switch slackErrorCode(err) {
		case "invalid_auth", "not_authed", "token_revoked", "account_inactive", "token_expired":
			return nil, status.Errorf(codes.InvalidArgument, "bot_token: rejected by Slack (%s)", slackErrorCode(err))
		}
		return nil, status.Errorf(codes.Unavailable, "slack auth.test: %v", err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.cfg = cfg
	p.client = client
	p.dir = newDirectory(client, cfg.DirectoryTTL)
	p.helper = helper
	return &proto.ConfigureResponse{}, nil
}

// ValidateAction validates one action's config.
func (p *Plugin) ValidateAction(_ context.Context, req *proto.ValidateActionRequest) (*proto.ValidateActionResponse, error) {
	var errs []string
	if e := req.GetEffect(); e != "" && e != effectType {
		errs = append(errs, fmt.Sprintf("effect: %q is not supported (only %q)", e, effectType))
	}
	_, cfgErrs := ParseActionConfig(req.GetConfig().AsMap())
	errs = append(errs, cfgErrs...)
	return &proto.ValidateActionResponse{Errors: errs}, nil
}

// Apply posts, edits or threads on the effect's messages, following its transition.
func (p *Plugin) Apply(ctx context.Context, req *proto.EffectRequest) (*proto.Result, error) {
	return p.handle(ctx, req, false), nil
}

// Clear resolves every open message of the effect (on_clear resolve or revert), or leaves
// them as they are (on_clear none).
func (p *Plugin) Clear(ctx context.Context, req *proto.EffectRequest) (*proto.Result, error) {
	return p.handle(ctx, req, true), nil
}

// Reconcile is not implemented yet: it reports no outcomes.
func (p *Plugin) Reconcile(context.Context, *proto.ReconcileRequest) (*proto.ReconcileResponse, error) {
	return &proto.ReconcileResponse{}, nil
}

func (p *Plugin) handle(ctx context.Context, req *proto.EffectRequest, clear bool) *proto.Result {
	r, res := p.prepare(req)
	if res != nil {
		return res
	}
	switch t := r.eff.Transition; {
	case clear, t == TransitionCleared, t == TransitionDisabled, t == TransitionRemoved:
		r.clear(ctx, clearReason(t))
	case t == TransitionActivated, t == TransitionRedelivered, t == "":
		r.converge(ctx, true)
	case t == TransitionUpdated:
		r.update(ctx)
	case t == TransitionRepeated:
		r.converge(ctx, false)
		if r.params.On.Repeated.Reply {
			r.replyOpen(ctx, tplRepeated)
		}
	case t == TransitionFinished:
		r.converge(ctx, false)
		if r.params.On.Finished.Reply {
			r.replyOpen(ctx, tplFinished)
		}
	case t == TransitionOccurred:
		r.postEvent(ctx)
	default:
		return failed(fmt.Sprintf("unknown transition %q", t))
	}
	res = r.result(ctx)
	r.finish()
	return res
}

// finish saves the run's refs for the next call on the effect, or forgets the effect once it
// is cleared (inactive and cleared without errors): the agent drops it after this report, and
// a later activation starts from the API's applied refs.
func (r *run) finish() {
	if r.eff.State == StateInactive && len(r.errs) == 0 {
		r.p.refs.forget(r.eff.ID)
		return
	}
	r.p.refs.save(r.eff.ID, r.refs)
}

// prepare parses a request into a run. A non-nil Result means the request can't run; r is
// returned when the effect ID is known.
func (p *Plugin) prepare(req *proto.EffectRequest) (*run, *proto.Result) {
	p.mu.RLock()
	client, dir := p.client, p.dir
	p.mu.RUnlock()
	eff, err := ParseEffect(req.GetEffectDocument())
	if err != nil {
		return nil, failed(err.Error())
	}
	r := &run{p: p, eff: eff, onClear: req.GetOnClear()}
	if client == nil {
		return r, failed("plugin is not configured")
	}
	cfg, errs := ParseActionConfig(req.GetActionConfig().AsMap())
	if len(errs) > 0 {
		return r, failed("invalid action config: " + strings.Join(errs, "; "))
	}
	params, err := ParseParams(req)
	if err != nil {
		return r, failed(err.Error())
	}
	scheme, _ := splitTarget(eff.Target)
	r.channel = scheme == SchemeChannel
	rd, err := newRenderer(params, cfg, r.channel)
	if err != nil {
		return r, failed(err.Error())
	}
	r.client, r.dir, r.params, r.rd = client, dir, params, rd
	r.refs = p.refs.load(eff)
	r.refs.pruneConfirmed(eff)
	return r, nil
}

func failed(msg string) *proto.Result {
	return &proto.Result{Status: effector.StatusFailed, Message: msg}
}

// run is one call's work on one effect.
type run struct {
	p       *Plugin
	client  *slack.Client
	dir     *directory
	eff     *Effect
	params  *Params
	rd      *renderer
	refs    *Refs
	channel bool
	onClear string // EffectRequest.on_clear: resolve, revert or none ("" is resolve)

	changed bool     // a message was posted or resolved
	errs    []string // failures, reported as the result's message
	stopped bool     // stop calling Slack (rate limited, or no conversation)
}

func (r *run) fail(err error) {
	r.errs = append(r.errs, describeError(err, r.refs.Conversation))
	var rl *rateLimitedError
	var te *targetError
	if errors.As(err, &rl) || errors.As(err, &te) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		r.stopped = true
	}
	switch slackErrorCode(err) {
	case "channel_not_found", "not_in_channel", "is_archived", "invalid_auth", "not_authed", "token_revoked", "missing_scope":
		r.stopped = true
	}
}

// conversation returns the effect's conversation, resolving the target on first use. The
// conversation in refs wins, so edits always go where the messages are.
func (r *run) conversation(ctx context.Context) (string, bool) {
	if r.stopped {
		return "", false
	}
	if r.refs.Conversation != "" {
		return r.refs.Conversation, true
	}
	res, err := r.dir.resolve(ctx, r.eff.Target)
	if err != nil {
		r.fail(err)
		return "", false
	}
	r.refs.Conversation = res.Conversation
	return res.Conversation, true
}

// converge posts a message for every listed subject without an open one (worded per
// on.activated), edits the others (only when their content changed, unless force), and
// resolves open messages of subjects that are no longer listed.
func (r *run) converge(ctx context.Context, force bool) {
	listed := map[string]bool{}
	for _, s := range r.eff.Trigger.Subjects {
		listed[s.ID] = true
		r.upsertOpen(ctx, s, force)
	}
	for _, key := range r.refs.openKeys() {
		if !listed[key] {
			r.resolve(ctx, key, "")
		}
	}
}

// update handles an "updated" transition: subjects that left (in changes.left, or no longer
// listed, so a lost earlier generation's departures are caught up too) are resolved (per
// on.cleared), entered ones are posted (per on.activated), and others edited if their
// content changed.
func (r *run) update(ctx context.Context) {
	listed := map[string]bool{}
	for _, s := range r.eff.Trigger.Subjects {
		listed[s.ID] = true
	}
	for _, id := range r.eff.Trigger.Changes.Left {
		if !listed[id] {
			r.resolve(ctx, id, "")
		}
	}
	for _, key := range r.refs.openKeys() {
		if !listed[key] {
			r.resolve(ctx, key, "")
		}
	}
	for _, s := range r.eff.Trigger.Subjects {
		r.upsertOpen(ctx, s, false)
	}
}

// On-clear values (EffectRequest.on_clear). For notify, revert means resolve.
const (
	OnClearResolve = "resolve"
	OnClearRevert  = "revert"
	OnClearNone    = "none"
)

// clear follows on_clear for a cleared effect: none leaves the messages as they are;
// resolve and revert (and an agent that doesn't send it) resolve every open message.
func (r *run) clear(ctx context.Context, reason string) {
	if r.onClear == OnClearNone {
		return
	}
	r.resolveAll(ctx, reason)
}

// resolveAll resolves every open message (per on.cleared).
func (r *run) resolveAll(ctx context.Context, reason string) {
	for _, key := range r.refs.openKeys() {
		r.resolve(ctx, key, reason)
	}
}

// replyOpen replies in the thread of every open message of a listed subject, once per
// generation, with the template at path rendered for its subject. An empty reply is
// skipped.
func (r *run) replyOpen(ctx context.Context, path string) {
	for _, s := range r.eff.Trigger.Subjects {
		ref, ok := r.refs.open(s.ID)
		if !ok || ref.ReplyGeneration == r.eff.Generation {
			continue
		}
		text, err := r.rd.reply(path, r.eff, s)
		if err != nil {
			r.errs = append(r.errs, err.Error())
			return
		}
		if text == "" || r.reply(ctx, ref.TS, text) {
			ref.ReplyGeneration = r.eff.Generation
		}
	}
}

func (r *run) upsertOpen(ctx context.Context, s Subject, force bool) {
	ref, open := r.refs.open(s.ID)
	msg, err := r.rd.open(r.eff, s)
	if err != nil {
		r.errs = append(r.errs, err.Error())
		return
	}
	conv, ok := r.conversation(ctx)
	if !ok {
		return
	}
	digest := msg.digest()
	if open {
		if !force && ref.Digest == digest {
			return
		}
		notFound, ok := r.edit(ctx, conv, ref.TS, msg)
		if ok {
			if ref.Digest != digest {
				r.changed = true
			}
			ref.Digest, ref.Title, ref.URL = digest, s.displayTitle(), s.URL
			return
		}
		if !notFound {
			return
		}
		// The message was deleted: post it again.
	}
	ts, ok := r.post(ctx, conv, msg, "")
	if !ok {
		return
	}
	r.refs.Messages[s.ID] = &MessageRef{TS: ts, State: MessageOpen, Title: s.displayTitle(), URL: s.URL, Digest: digest}
	r.changed = true
}

// resolve stops tracking key's open message, per on.cleared: it edits the message to
// resolved (resolve) and replies in its thread (reply, unless the message was deleted). With
// both off, the message is left as it is. The templates are rendered before calling Slack, so
// a template error changes nothing.
func (r *run) resolve(ctx context.Context, key, reason string) {
	ref, ok := r.refs.open(key)
	if !ok {
		return
	}
	cleared := r.params.On.Cleared
	var msg message
	var text string
	var err error
	if cleared.Resolve {
		if msg, err = r.rd.resolved(r.eff, key, ref, reason); err != nil {
			r.errs = append(r.errs, err.Error())
			return
		}
	}
	if cleared.Reply {
		s, listed := r.eff.subject(key)
		if !listed {
			s = Subject{ID: key, Title: ref.Title, URL: ref.URL}
		}
		if text, err = r.rd.reply(tplCleared, r.eff, s); err != nil {
			r.errs = append(r.errs, err.Error())
			return
		}
	}
	notFound := false
	if cleared.Resolve {
		conv, ok := r.conversation(ctx)
		if !ok {
			return
		}
		if notFound, ok = r.edit(ctx, conv, ref.TS, msg); !ok && !notFound {
			return
		}
		ref.Digest = msg.digest()
	}
	ref.State = MessageResolved
	r.changed = true
	if cleared.Reply && text != "" && !notFound {
		r.reply(ctx, ref.TS, text)
	}
}

// postEvent posts the one message of an occurred effect (on.occurred.text), once.
func (r *run) postEvent(ctx context.Context) {
	if _, ok := r.refs.Messages[eventKey]; ok {
		return
	}
	msg, err := r.rd.event(r.eff)
	if err != nil {
		r.errs = append(r.errs, err.Error())
		return
	}
	conv, ok := r.conversation(ctx)
	if !ok {
		return
	}
	ts, ok := r.post(ctx, conv, msg, "")
	if !ok {
		return
	}
	title := "event"
	if r.eff.Trigger.Event != nil && r.eff.Trigger.Event.Type != "" {
		title = r.eff.Trigger.Event.Type
	}
	r.refs.Messages[eventKey] = &MessageRef{TS: ts, State: MessagePosted, Title: title, Digest: msg.digest()}
	r.changed = true
}

func (r *run) msgOptions(msg message) []slack.MsgOption {
	opts := []slack.MsgOption{
		slack.MsgOptionText(msg.Text, false),
		slack.MsgOptionBlocks(msg.Blocks...),
		slack.MsgOptionDisableLinkUnfurl(),
	}
	if r.channel {
		opts = append(opts, slack.MsgOptionLinkNames(true))
	}
	return opts
}

func (r *run) post(ctx context.Context, conv string, msg message, thread string) (string, bool) {
	if r.stopped {
		return "", false
	}
	opts := r.msgOptions(msg)
	if thread != "" {
		opts = append(opts, slack.MsgOptionTS(thread))
	}
	var ts string
	err := withRateLimit(ctx, func() error {
		var err error
		_, ts, err = r.client.PostMessageContext(ctx, conv, opts...)
		return err
	})
	if err != nil {
		r.fail(err)
		return "", false
	}
	return ts, true
}

// edit updates a message. notFound reports Slack's message_not_found.
func (r *run) edit(ctx context.Context, conv, ts string, msg message) (notFound, ok bool) {
	if r.stopped {
		return false, false
	}
	err := withRateLimit(ctx, func() error {
		_, _, _, err := r.client.UpdateMessageContext(ctx, conv, ts, r.msgOptions(msg)...)
		return err
	})
	if err == nil {
		return false, true
	}
	if slackErrorCode(err) == "message_not_found" {
		return true, false
	}
	r.fail(err)
	return false, false
}

func (r *run) reply(ctx context.Context, thread, text string) bool {
	conv, ok := r.conversation(ctx)
	if !ok {
		return false
	}
	_, ok = r.post(ctx, conv, message{Text: text, Blocks: []slack.Block{slack.NewSectionBlock(mrkdwn(text), nil, nil)}}, thread)
	return ok
}

// result builds the call's Result: refs with the full messages map, a permalink per
// message, and applied or failed.
func (r *run) result(ctx context.Context) *proto.Result {
	res := &proto.Result{Status: effector.StatusApplied}
	if len(r.errs) > 0 {
		res.Status = effector.StatusFailed
		res.Message = strings.Join(dedupe(r.errs), "; ")
	} else {
		open := len(r.refs.openKeys())
		res.Message = fmt.Sprintf("%d open Slack message(s)", open)
	}
	if r.refs.Conversation != "" {
		known := r.eff.appliedPermalinks()
		for _, key := range r.refs.sortedKeys() {
			m := r.refs.Messages[key]
			title := m.Title
			if title == "" {
				title = key
			}
			href := r.permalink(ctx, m, known[title])
			if href == "" {
				continue
			}
			if m.State == MessageResolved {
				title += " (resolved)"
			}
			res.Links = append(res.Links, &proto.Link{Rel: "message", Href: href, Title: title})
		}
	}
	if s, err := r.refs.toStruct(); err == nil {
		res.Refs = s
	}
	return res
}

// permalink returns a message's permalink: the one kept in its ref, else the one the API
// sent back in applied.links for it (after a restart), else chat.getPermalink (unless Slack
// calls stopped). It is kept in the ref, so it is fetched once per message. Failures only
// drop the link.
func (r *run) permalink(ctx context.Context, m *MessageRef, known string) string {
	if m.Permalink != "" || m.TS == "" {
		return m.Permalink
	}
	if strings.HasPrefix(known, "https://") {
		m.Permalink = known
		return known
	}
	if r.stopped {
		return ""
	}
	href, err := r.client.GetPermalinkContext(ctx, &slack.PermalinkParameters{Channel: r.refs.Conversation, Ts: m.TS})
	if err != nil || !strings.HasPrefix(href, "https://") {
		return ""
	}
	m.Permalink = href
	return href
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	out := in[:0:0]
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}
