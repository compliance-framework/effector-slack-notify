package internal

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/slack-go/slack/slacktest"
)

// fakeSlack is a Slack workspace on top of slacktest: channels, users, DMs and messages,
// with per-method rate limits.
type fakeSlack struct {
	t      *testing.T
	server *slacktest.Server

	mu        sync.Mutex
	channels  map[string]string // name -> ID
	users     []map[string]any
	emails    map[string]string // email -> user ID
	messages  map[string]*fakeMessage
	nextTS    int
	calls     map[string]int
	posts     []*fakeMessage // every chat.postMessage, in order
	updates   []*fakeMessage // every chat.update, in order
	rateLimit map[string]int // method -> remaining 429 responses

	pageSize int                      // conversations.list page size; 0 answers in one page
	cursors  []string                 // every conversations.list cursor received, in order
	block    map[string]chan struct{} // method -> answered once the channel is closed
}

type fakeMessage struct {
	Channel, TS, ThreadTS, Text, Blocks string
	LinkNames                           bool
}

func newFakeSlack(t *testing.T) *fakeSlack {
	t.Helper()
	f := &fakeSlack{
		t:         t,
		channels:  map[string]string{"platform-alerts": "C0PLATFORM1", "payments": "C0PAYMENTS1"},
		emails:    map[string]string{},
		messages:  map[string]*fakeMessage{},
		nextTS:    1,
		calls:     map[string]int{},
		rateLimit: map[string]int{},
		block:     map[string]chan struct{}{},
	}
	f.addUser("U0ALICE0001", "alice", "Alice")
	f.addUser("U0BOB000001", "bob", "gus")
	f.addUser("U0GUS000001", "gustavo", "gus")
	f.addUser("U0DAVE00001", "dave.smith", "Dave")
	f.addUser("U0FRANK0001", "frank", "") // no display name
	f.addUser("U0GRACE0001", "grace.h", "Grace Hopper")
	f.addUser("U0JOSE00001", "jose", "José")
	f.addUser("U0ZOE000001", "zoe", "Zoë 🚀")
	f.addUser("U0ASMITH001", "asmith", "Alice Smith (she/her)")
	f.users = append(f.users, map[string]any{"id": "U0BOT000001", "name": "deploybot", "is_bot": true, "profile": map[string]any{"display_name": "Deploy Bot"}})
	f.emails["alice@example.com"] = "U0ALICE0001"
	f.users = append(f.users, map[string]any{"id": "U0DELETED01", "name": "carol", "deleted": true, "profile": map[string]any{}})

	handlers := map[string]http.HandlerFunc{
		"/conversations.list":  f.conversationsList,
		"/users.list":          f.usersList,
		"/users.lookupByEmail": f.lookupByEmail,
		"/conversations.open":  f.conversationsOpen,
		"/chat.postMessage":    f.postMessage,
		"/chat.update":         f.update,
		"/chat.getPermalink":   f.permalink,
	}
	f.server = slacktest.NewTestServer(func(c slacktest.Customize) {
		for path, h := range handlers {
			method := strings.TrimPrefix(path, "/")
			c.Handle(path, func(w http.ResponseWriter, r *http.Request) {
				_ = r.ParseForm()
				f.mu.Lock()
				f.calls[method]++
				limited := f.rateLimit[method] > 0
				if limited {
					f.rateLimit[method]--
				}
				block := f.block[method]
				f.mu.Unlock()
				if block != nil {
					<-block
				}
				if limited {
					w.Header().Set("Retry-After", "1")
					w.WriteHeader(http.StatusTooManyRequests)
					_, _ = w.Write([]byte(`{"ok":false,"error":"ratelimited"}`))
					return
				}
				h(w, r)
			})
		}
	})
	f.server.Start()
	t.Cleanup(f.server.Stop)
	return f
}

func (f *fakeSlack) url() string { return f.server.GetAPIURL() }

func (f *fakeSlack) addUser(id, name, display string) {
	f.users = append(f.users, map[string]any{"id": id, "name": name, "profile": map[string]any{"display_name": display}})
}

func (f *fakeSlack) callCount(method string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls[method]
}

// seed adds an existing message, as if posted by an earlier call.
func (f *fakeSlack) seed(channel, ts string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.messages[channel+"/"+ts] = &fakeMessage{Channel: channel, TS: ts, Text: "seeded"}
}

// topLevelPosts and replies split chat.postMessage calls.
func (f *fakeSlack) topLevelPosts() []*fakeMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*fakeMessage
	for _, m := range f.posts {
		if m.ThreadTS == "" {
			out = append(out, m)
		}
	}
	return out
}

func (f *fakeSlack) replies() []*fakeMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []*fakeMessage
	for _, m := range f.posts {
		if m.ThreadTS != "" {
			out = append(out, m)
		}
	}
	return out
}

func (f *fakeSlack) allUpdates() []*fakeMessage {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*fakeMessage(nil), f.updates...)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func slackError(w http.ResponseWriter, code string) {
	writeJSON(w, map[string]any{"ok": false, "error": code})
}

// conversationsList answers in pages of pageSize channels, sorted by name; the cursor is
// the index of the page's first channel.
func (f *fakeSlack) conversationsList(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cursor := r.Form.Get("cursor")
	f.cursors = append(f.cursors, cursor)
	names := make([]string, 0, len(f.channels))
	for name := range f.channels {
		names = append(names, name)
	}
	sort.Strings(names)
	start, _ := strconv.Atoi(cursor)
	end, next := len(names), ""
	if f.pageSize > 0 && start+f.pageSize < len(names) {
		end, next = start+f.pageSize, strconv.Itoa(start+f.pageSize)
	}
	chans := []map[string]any{}
	for _, name := range names[min(start, len(names)):end] {
		chans = append(chans, map[string]any{"id": f.channels[name], "name": name, "is_channel": true})
	}
	writeJSON(w, map[string]any{"ok": true, "channels": chans, "response_metadata": map[string]any{"next_cursor": next}})
}

func (f *fakeSlack) usersList(w http.ResponseWriter, _ *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	writeJSON(w, map[string]any{"ok": true, "members": f.users, "response_metadata": map[string]any{"next_cursor": ""}})
}

func (f *fakeSlack) lookupByEmail(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	id, ok := f.emails[r.Form.Get("email")]
	f.mu.Unlock()
	if !ok {
		slackError(w, "users_not_found")
		return
	}
	writeJSON(w, map[string]any{"ok": true, "user": map[string]any{"id": id}})
}

func (f *fakeSlack) conversationsOpen(w http.ResponseWriter, r *http.Request) {
	user := r.Form.Get("users")
	if !strings.HasPrefix(user, "U") && !strings.HasPrefix(user, "W") {
		slackError(w, "user_not_found")
		return
	}
	writeJSON(w, map[string]any{"ok": true, "channel": map[string]any{"id": "D" + user[1:]}})
}

func (f *fakeSlack) knownConversationLocked(ch string) bool {
	if strings.HasPrefix(ch, "D") {
		return true
	}
	for _, id := range f.channels {
		if id == ch {
			return true
		}
	}
	return false
}

func (f *fakeSlack) postMessage(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ch := r.Form.Get("channel")
	if !f.knownConversationLocked(ch) {
		slackError(w, "channel_not_found")
		return
	}
	thread := r.Form.Get("thread_ts")
	if thread != "" && f.messages[ch+"/"+thread] == nil {
		slackError(w, "thread_not_found")
		return
	}
	ts := fmt.Sprintf("1764500000.%06d", f.nextTS)
	f.nextTS++
	m := &fakeMessage{Channel: ch, TS: ts, ThreadTS: thread, Text: r.Form.Get("text"), Blocks: unescapeJSON(r.Form.Get("blocks")), LinkNames: linkNames(r)}
	f.posts = append(f.posts, m)
	f.messages[ch+"/"+ts] = m
	writeJSON(w, map[string]any{"ok": true, "channel": ch, "ts": ts})
}

func (f *fakeSlack) update(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	ch, ts := r.Form.Get("channel"), r.Form.Get("ts")
	if !f.knownConversationLocked(ch) {
		slackError(w, "channel_not_found")
		return
	}
	m := f.messages[ch+"/"+ts]
	if m == nil {
		slackError(w, "message_not_found")
		return
	}
	m.Text, m.Blocks = r.Form.Get("text"), unescapeJSON(r.Form.Get("blocks"))
	f.updates = append(f.updates, &fakeMessage{Channel: ch, TS: ts, Text: m.Text, Blocks: m.Blocks, LinkNames: linkNames(r)})
	writeJSON(w, map[string]any{"ok": true, "channel": ch, "ts": ts, "text": m.Text})
}

func (f *fakeSlack) permalink(w http.ResponseWriter, r *http.Request) {
	ch, ts := r.Form.Get("channel"), r.Form.Get("message_ts")
	writeJSON(w, map[string]any{"ok": true, "channel": ch, "permalink": fmt.Sprintf("https://acme.slack.com/archives/%s/p%s", ch, strings.ReplaceAll(ts, ".", ""))})
}

func linkNames(r *http.Request) bool {
	return r.Form.Get("link_names") == "true" || r.Form.Get("link_names") == "1"
}
