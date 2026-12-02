package internal

import (
	"encoding/json"
	"sort"
	"sync"

	"google.golang.org/protobuf/types/known/structpb"
)

// Message states kept in refs.
const (
	MessageOpen     = "open"
	MessageResolved = "resolved"
	// MessagePosted is the one message of an occurred (event) effect: never edited or resolved.
	MessagePosted = "posted"
)

// eventKey is the messages key of the one message posted for an occurred (event) effect.
const eventKey = "_event"

// Refs is the plugin state for one effect, stored by the API as the effect's refs:
//
//	{"conversation": "D0123ABCD", "messages": {"<subject-id>": {"ts": "...", "state": "open"}}}
//
// The API merges refs key by key at the top level, so every report carries the full
// messages map.
type Refs struct {
	Conversation string                 `json:"conversation,omitempty"`
	Messages     map[string]*MessageRef `json:"messages,omitempty"`
}

// MessageRef is the Slack message kept for one subject. ts and state are the contract in
// the LLD; the rest is bookkeeping so edits, resolves and thread replies are idempotent and
// can be rendered without the subject (a cleared effect no longer lists it).
type MessageRef struct {
	TS    string `json:"ts"`
	State string `json:"state"`
	// Title and URL of the subject, to render the resolved message.
	Title string `json:"title,omitempty"`
	URL   string `json:"url,omitempty"`
	// Digest of the last rendered content, so "updated" only edits changed messages.
	Digest string `json:"digest,omitempty"`
	// ReplyGeneration is the effect generation of the last repeat/finished thread reply,
	// so a retried generation doesn't reply twice.
	ReplyGeneration uint64 `json:"reply-generation,omitempty"`
	// Permalink is the message's permalink, fetched once (chat.getPermalink).
	Permalink string `json:"permalink,omitempty"`
}

func (r *Refs) clone() *Refs {
	out := &Refs{Conversation: r.Conversation, Messages: map[string]*MessageRef{}}
	for k, m := range r.Messages {
		c := *m
		out.Messages[k] = &c
	}
	return out
}

// openKeys returns the keys of open messages, sorted.
func (r *Refs) openKeys() []string {
	var keys []string
	for k, m := range r.Messages {
		if m.State == MessageOpen {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}

func (r *Refs) sortedKeys() []string {
	keys := make([]string, 0, len(r.Messages))
	for k := range r.Messages {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// open returns the open message for key, if any.
func (r *Refs) open(key string) (*MessageRef, bool) {
	m, ok := r.Messages[key]
	if !ok || m.State != MessageOpen || m.TS == "" {
		return nil, false
	}
	return m, true
}

// pruneConfirmed drops resolved subject messages whose resolve the API already has
// (applied.refs shows the same message resolved): they need no more edits, and keeping them
// would grow refs with every subject that ever left. The event message is kept, so it is
// never posted twice; a subject that comes back gets a new message, as it would anyway.
func (r *Refs) pruneConfirmed(eff *Effect) {
	if eff.Applied == nil || eff.Applied.Refs == nil {
		return
	}
	confirmed := decodeRefs(eff.Applied.Refs)
	for k, m := range r.Messages {
		if k == eventKey || m.State != MessageResolved {
			continue
		}
		if c, ok := confirmed.Messages[k]; ok && c.State == MessageResolved && c.TS == m.TS {
			delete(r.Messages, k)
		}
	}
}

// decodeRefs reads refs from an effect's applied block.
func decodeRefs(raw map[string]any) *Refs {
	refs := &Refs{Messages: map[string]*MessageRef{}}
	if raw == nil {
		return refs
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return refs
	}
	_ = json.Unmarshal(b, refs)
	if refs.Messages == nil {
		refs.Messages = map[string]*MessageRef{}
	}
	for k, m := range refs.Messages {
		if m == nil {
			delete(refs.Messages, k)
		}
	}
	return refs
}

// toStruct encodes refs for a Result.
func (r *Refs) toStruct() (*structpb.Struct, error) {
	b, err := json.Marshal(r)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	if _, ok := m["messages"]; !ok {
		m["messages"] = map[string]any{}
	}
	return structpb.NewStruct(m)
}

// refStore keeps the latest refs per effect in memory. The API is the store of record (the
// effect's applied.refs), but a retry of the same generation carries the refs from before
// the failed attempt, so the plugin prefers what it wrote itself during this process.
type refStore struct {
	mu   sync.Mutex
	refs map[string]*Refs
}

func newRefStore() *refStore { return &refStore{refs: map[string]*Refs{}} }

// load returns the refs to start from for eff: what this process last wrote for it, or
// the API's applied refs.
func (s *refStore) load(eff *Effect) *Refs {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.refs[eff.ID]; ok {
		return r.clone()
	}
	if eff.Applied != nil {
		return decodeRefs(eff.Applied.Refs)
	}
	return decodeRefs(nil)
}

func (s *refStore) save(effectID string, r *Refs) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refs[effectID] = r.clone()
}

// forget drops what the store holds for an effect (it was cleared).
func (s *refStore) forget(effectID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.refs, effectID)
}

func (s *refStore) has(effectID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.refs[effectID]
	return ok
}
