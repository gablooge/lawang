package slack_test

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/gablooge/lawang/internal/provider"
	"github.com/gablooge/lawang/internal/provider/slack"
	"github.com/gablooge/lawang/internal/record"
)

// messageEvent is a minimal event_callback around one inner event, for the cases a fixture would
// be too long to vary.
func messageEvent(inner string) []byte {
	return []byte(`{"type":"event_callback","team_id":"T0PLACEHOLD","api_app_id":"A0PLACEHOLD","event":` + inner + `}`)
}

// The hub looks a Slack delivery up by its workspace, and by nothing narrower: one app serves many
// workspaces, so its id names no registration (SubscriptionFor).
func TestDeliveryKeysAreTheWorkspace(t *testing.T) {
	p := newProvider(t)
	for _, name := range []string{
		"webhook_message_channel.json", "webhook_message_im.json", "webhook_message_changed.json",
		"webhook_thread_reply.json", "webhook_bot_message.json",
	} {
		keys, err := p.DeliveryKeys(fixture(t, name), provider.Header{})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if keys != (provider.DeliveryKeys{Workspace: "T0PLACEHOLD"}) {
			t.Errorf("%s: keys %+v, want the team id as the workspace and nothing else", name, keys)
		}
	}
	// A body whose event this package would refuse still names its owner, so it reaches its
	// owner's queue as a dead letter instead of being parked as unreadable.
	keys, err := p.DeliveryKeys([]byte(`{"type":"event_callback","team_id":"T0PLACEHOLD","event":{"type":"reaction_added"}}`), provider.Header{})
	if err != nil || keys.Workspace != "T0PLACEHOLD" {
		t.Fatalf("a delivery of an unhandled event: %+v, %v", keys, err)
	}
}

func TestDeliveryKeysRefuse(t *testing.T) {
	p := newProvider(t)
	for name, body := range map[string]string{
		"no team id":                     `{"type":"event_callback"}`,
		"an empty team id":               `{"team_id":""}`,
		"a lowercase team id":            `{"team_id":"t0placehold"}`,
		"a team id with a colon":         `{"team_id":"T0:1"}`,
		"a team id with a slash":         `{"team_id":"T0/1"}`,
		"a team id over the bound":       `{"team_id":"` + strings.Repeat("T", 65) + `"}`,
		"a team id that is not a string": `{"team_id":12}`,
		"two documents":                  `{"team_id":"T0PLACEHOLD"}{"team_id":"T0OTHER"}`,
		"not JSON":                       `team_id=T0PLACEHOLD`,
		"bytes that are not UTF-8":       "{\"team_id\":\"T0PLACEHOLD\",\"x\":\"\xff\"}",
	} {
		if _, err := p.DeliveryKeys([]byte(body), provider.Header{}); !errors.Is(err, slack.ErrBadDelivery) {
			t.Errorf("%s: err = %v, want ErrBadDelivery", name, err)
		}
	}
	// The bound itself is accepted, so the refusal above is the bound.
	if _, err := p.DeliveryKeys([]byte(`{"team_id":"`+strings.Repeat("T", 64)+`"}`), provider.Header{}); err != nil {
		t.Errorf("a team id of 64 characters: %v", err)
	}
}

// Every documented message shape is one change about one message, named "slack:{channel}:{ts}".
// An edit is a change about the message it edits, never about the edit.
func TestParseNamesTheMessage(t *testing.T) {
	p := newProvider(t)
	for _, tc := range []struct{ file, want string }{
		{"webhook_message_channel.json", "slack:C0GENERAL:1752064245.000200"},
		{"webhook_message_im.json", "slack:D0PLACEDM1:1752064300.000100"},
		{"webhook_message_changed.json", "slack:C0GENERAL:1752064245.000200"},
		{"webhook_thread_reply.json", "slack:C0GENERAL:1752064500.000400"},
		{"webhook_bot_message.json", "slack:G0PLACEPRIV:1752064600.000500"},
	} {
		body := fixture(t, tc.file)
		c := parseOne(t, p, body)
		if c.ExternalID != tc.want {
			t.Errorf("%s: external id %q, want %q", tc.file, c.ExternalID, tc.want)
		}
		if c.Op != record.OpUpsert {
			t.Errorf("%s: op %q", tc.file, c.Op)
		}
		if !bytes.Equal(c.Payload, body) {
			t.Errorf("%s: the payload is not the delivery", tc.file)
		}
		// The payload is a copy: the accept path's buffer is not the change's to keep.
		body[0] = 'X'
		if c.Payload[0] == 'X' {
			t.Errorf("%s: the payload aliases the body it was parsed from", tc.file)
		}
	}
}

// Slack writes lines about a channel as messages (a join, a topic, a pin), and a workspace
// subscribed to message events receives them whether it wants them or not. They are no change,
// and not a dead letter either, so they do not bury the dead letters that matter.
func TestParseIgnoresWhatSlackSaysAboutTheChannel(t *testing.T) {
	p := newProvider(t)
	for _, subtype := range []string{
		"channel_join", "channel_leave", "channel_topic", "channel_purpose", "channel_name",
		"channel_archive", "channel_unarchive", "group_join", "group_leave", "group_topic",
		"group_purpose", "group_name", "group_archive", "group_unarchive", "pinned_item",
		"unpinned_item", "message_replied",
	} {
		changes, err := p.Parse(messageEvent(`{"type":"message","subtype":"` + subtype + `","channel":"C0GENERAL","ts":"1752064245.000200"}`))
		if err != nil || len(changes) != 0 {
			t.Errorf("%s: %d changes, %v; want none and no error", subtype, len(changes), err)
		}
	}
}

// Everything outside the two closed sets is refused, and the refusal is a dead letter an operator
// sees. A deletion above all: v0.1 sends no tombstone, so a deleted message cannot be delivered,
// and it is the one event an operator may need to act on at a sink by hand.
func TestParseRefuses(t *testing.T) {
	p := newProvider(t)
	ok := `{"type":"message","channel":"C0GENERAL","user":"U0PLACEBEN","text":"x","ts":"1752064245.000200","channel_type":"channel"}`
	// The premise: the base case parses, so every refusal below is the one change it makes.
	if c := parseOne(t, p, messageEvent(ok)); c.ExternalID != "slack:C0GENERAL:1752064245.000200" {
		t.Fatalf("the base case parsed to %q", c.ExternalID)
	}
	for name, body := range map[string][]byte{
		"a deleted message":                  messageEvent(`{"type":"message","subtype":"message_deleted","channel":"C0GENERAL","ts":"1752064400.000300","deleted_ts":"1752064245.000200"}`),
		"a subtype nobody has looked at":     messageEvent(strings.Replace(ok, `"type":"message"`, `"type":"message","subtype":"huddle_thread"`, 1)),
		"an event that is not a message":     messageEvent(`{"type":"reaction_added","user":"U0PLACEBEN"}`),
		"no event":                           []byte(`{"type":"event_callback","team_id":"T0PLACEHOLD"}`),
		"an event that is null":              []byte(`{"type":"event_callback","team_id":"T0PLACEHOLD","event":null}`),
		"the URL challenge":                  fixture(t, "webhook_url_verification.json"),
		"Slack rate limiting the app":        []byte(`{"token":"x","type":"app_rate_limited","team_id":"T0PLACEHOLD","minute_rate_limited":1518467820,"api_app_id":"A0PLACEHOLD"}`),
		"no envelope type":                   []byte(`{"team_id":"T0PLACEHOLD","event":` + ok + `}`),
		"no team id":                         []byte(`{"type":"event_callback","event":` + ok + `}`),
		"no channel":                         messageEvent(strings.Replace(ok, `"channel":"C0GENERAL",`, ``, 1)),
		"a channel id with a colon":          messageEvent(strings.Replace(ok, `C0GENERAL`, `C0:GENERAL`, 1)),
		"a lowercase channel id":             messageEvent(strings.Replace(ok, `C0GENERAL`, `c0general`, 1)),
		"a channel type nobody knows":        messageEvent(strings.Replace(ok, `"channel_type":"channel"`, `"channel_type":"app_home"`, 1)),
		"no ts":                              messageEvent(strings.Replace(ok, `"ts":"1752064245.000200",`, ``, 1)),
		"a ts with five fractional digits":   messageEvent(strings.Replace(ok, `1752064245.000200`, `1752064245.00020`, 1)),
		"a ts with seven fractional digits":  messageEvent(strings.Replace(ok, `1752064245.000200`, `1752064245.0002000`, 1)),
		"a ts of nine digits of seconds":     messageEvent(strings.Replace(ok, `1752064245.000200`, `999999999.000200`, 1)),
		"a ts with a leading zero":           messageEvent(strings.Replace(ok, `1752064245.000200`, `0752064245.000200`, 1)),
		"a ts with a colon":                  messageEvent(strings.Replace(ok, `1752064245.000200`, `1752064245:000200`, 1)),
		"a ts that is a number":              messageEvent(strings.Replace(ok, `"1752064245.000200"`, `1752064245.000200`, 1)),
		"a thread ts that is not a ts":       messageEvent(strings.Replace(ok, `"ts":`, `"thread_ts":"yesterday","ts":`, 1)),
		"an event ts that is not a ts":       messageEvent(strings.Replace(ok, `"ts":`, `"event_ts":"1752064245","ts":`, 1)),
		"a user id with a slash":             messageEvent(strings.Replace(ok, `U0PLACEBEN`, `U0/BEN`, 1)),
		"a bot id with a space":              messageEvent(strings.Replace(ok, `"user":"U0PLACEBEN"`, `"bot_id":"B0 BOT"`, 1)),
		"an edit with no message":            messageEvent(`{"type":"message","subtype":"message_changed","channel":"C0GENERAL","ts":"1752064400.000300"}`),
		"an edit whose message is a join":    messageEvent(`{"type":"message","subtype":"message_changed","channel":"C0GENERAL","ts":"1752064400.000300","message":{"type":"message","subtype":"channel_join","ts":"1752064245.000200"}}`),
		"an edit whose message is an edit":   messageEvent(`{"type":"message","subtype":"message_changed","channel":"C0GENERAL","ts":"1752064400.000300","message":{"type":"message","subtype":"message_changed","ts":"1752064245.000200"}}`),
		"an edit of something not a message": messageEvent(`{"type":"message","subtype":"message_changed","channel":"C0GENERAL","ts":"1752064400.000300","message":{"type":"file","ts":"1752064245.000200"}}`),
		"an edit whose edited ts is wrong":   messageEvent(`{"type":"message","subtype":"message_changed","channel":"C0GENERAL","ts":"1752064400.000300","message":{"type":"message","ts":"1752064245.000200","edited":{"ts":"soon"}}}`),
		"an edit whose own ts is wrong":      messageEvent(`{"type":"message","subtype":"message_changed","channel":"C0GENERAL","ts":"later","message":{"type":"message","ts":"1752064245.000200"}}`),
		"two documents":                      append(messageEvent(ok), []byte(`{}`)...),
		"bytes that are not UTF-8":           messageEvent(strings.Replace(ok, `"text":"x"`, "\"text\":\"\xff\"", 1)),
		"not JSON":                           []byte(`not json`),
	} {
		changes, err := p.Parse(body)
		if !errors.Is(err, slack.ErrBadDelivery) {
			t.Errorf("%s: %d changes, err = %v, want ErrBadDelivery", name, len(changes), err)
		}
		if err != nil && strings.Contains(err.Error(), "C0GENERAL") {
			t.Errorf("%s: the error quotes the delivery: %v", name, err)
		}
	}
}

// Each documented ordinary subtype is content, and is one change.
func TestParseTakesEveryContentSubtype(t *testing.T) {
	p := newProvider(t)
	for _, subtype := range []string{"bot_message", "me_message", "thread_broadcast", "file_share"} {
		body := messageEvent(`{"type":"message","subtype":"` + subtype + `","channel":"C0GENERAL","user":"U0PLACEBEN","text":"x","ts":"1752064245.000200","channel_type":"channel"}`)
		if c := parseOne(t, p, body); c.ExternalID != "slack:C0GENERAL:1752064245.000200" {
			t.Errorf("%s: %q", subtype, c.ExternalID)
		}
	}
}
