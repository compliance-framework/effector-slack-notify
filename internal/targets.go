package internal

// Target schemes.
const (
	SchemeChannel = "slack-channel"
	SchemeUser    = "slack-user"
	SchemeEmail   = "slack-email"
	SchemeHandle  = "slack-handle"
)

// targetScheme is a scheme's manifest entry.
type targetScheme struct {
	name, pattern, description, example string
}

var targetSchemes = []targetScheme{
	{SchemeChannel, `^(#[a-z0-9._-]{1,80}|C[A-Z0-9]{8,})$`, "A Slack channel, by #name or by channel ID", "slack-channel:#platform-alerts"},
	{SchemeUser, `^[UW][A-Z0-9]{8,}$`, "A Slack member ID; the plugin sends a DM", "slack-user:U0123ABCDE"},
	{SchemeEmail, `^[^@\s]+@[^@\s]+$`, "The email of a Slack member; the plugin sends a DM", "slack-email:alice@example.com"},
	{SchemeHandle, `^[a-z0-9._-]{1,80}$`, "A Slack username (name, then display name); the plugin sends a DM", "slack-handle:alice"},
}
