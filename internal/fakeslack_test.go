package internal

import (
	"testing"

	"github.com/slack-go/slack/slacktest"
)

// fakeSlack is a Slack workspace on top of slacktest. For now it only answers slacktest's
// defaults, auth.test among them.
type fakeSlack struct {
	server *slacktest.Server
}

func newFakeSlack(t *testing.T) *fakeSlack {
	t.Helper()
	f := &fakeSlack{server: slacktest.NewTestServer()}
	f.server.Start()
	t.Cleanup(f.server.Stop)
	return f
}

func (f *fakeSlack) url() string { return f.server.GetAPIURL() }
