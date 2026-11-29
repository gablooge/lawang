package slack

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"time"
	"unicode/utf8"

	"github.com/gablooge/lawang/internal/provider"
	"github.com/gablooge/lawang/internal/record"
)

// ErrBadDelivery reports a body Slack would not have sent, or one this package will not build a
// record out of. internal/pipeline treats a Parse error as a dead letter, because the same stored
// bytes produce the same answer next time, so every one of these is a delivery an operator sees
// rather than something quietly turned into a record.
//
// It never quotes the delivery.
var ErrBadDelivery = errors.New("slack: bad delivery")

// maxID bounds every Slack identifier this package reads off a delivery. A team, channel, user or
// bot id is an uppercase letter and a handful of uppercase letters and digits ("T123ABC456",
// "C0GENERAL"), so 64 is far above all of them and far below anything that would be a problem in
// a query string or an index.
const maxID = 64

// The envelope types and the one inner event type this package knows
// (https://docs.slack.dev/apis/events-api/).
const (
	typeEventCallback = "event_callback"
	typeAppRateLimit  = "app_rate_limited"
	typeMessage       = "message"
	subtypeChanged    = "message_changed"
	subtypeDeleted    = "message_deleted"
	subtypeBotMessage = "bot_message"
)

// content is every message subtype this package turns into a record: a message somebody (or a
// bot) wrote, in whatever form Slack delivered it. The empty subtype is an ordinary message.
//
// message_changed is not here, because it is not content: it is an envelope around the edited
// message, whose own subtype must be one of these.
var content = map[string]bool{
	"":                 true,
	subtypeBotMessage:  true,
	"me_message":       true,
	"thread_broadcast": true,
	"file_share":       true,
}

// ignored is every message subtype that is known and deliberately produces no record. Each of
// them is Slack writing a line about the channel rather than somebody writing content, and a
// workspace subscribed to the message events receives them whether it wants them or not, so
// dead-lettering them would bury the dead letters that matter. They are stored like any delivery
// and Parse turns them into no change.
//
// message_deleted is not here, because it is never stored at all: Ignored drops it at the hub,
// before the outbox, since its body carries the deleted text (ADR 18, decision 6). Nor is any
// subtype nobody has looked at: the set of what is ignored is closed, and everything outside it
// and outside content is a dead letter.
var ignored = map[string]bool{
	"channel_join":      true,
	"channel_leave":     true,
	"channel_topic":     true,
	"channel_purpose":   true,
	"channel_name":      true,
	"channel_archive":   true,
	"channel_unarchive": true,
	"group_join":        true,
	"group_leave":       true,
	"group_topic":       true,
	"group_purpose":     true,
	"group_name":        true,
	"group_archive":     true,
	"group_unarchive":   true,
	"pinned_item":       true,
	"unpinned_item":     true,
	"message_replied":   true,
}

// envelope is the part of an Events API body this package reads. Unknown fields are ignored on
// purpose, which is the one place this package is not strict: Slack adds fields to its payloads,
// and a decoder that refused them would dead-letter every delivery of a workspace the day it did.
// Everything this package does read is checked before it is used.
type envelope struct {
	Type   string `json:"type"`
	TeamID string `json:"team_id"`
	Event  *event `json:"event"`
}

// message is a Slack message as an event carries it: at the top of a message event, and inside a
// message_changed event as the message after the edit.
type message struct {
	Type     string `json:"type"`
	Subtype  string `json:"subtype"`
	User     string `json:"user"`
	BotID    string `json:"bot_id"`
	Username string `json:"username"`
	Text     string `json:"text"`
	TS       string `json:"ts"`
	ThreadTS string `json:"thread_ts"`
	Edited   *struct {
		TS string `json:"ts"`
	} `json:"edited"`
}

// event is the inner event of an event_callback. For an ordinary message the message is the
// event itself; for message_changed it is Message, and the event's own ts is when the change
// happened.
type event struct {
	message
	Channel     string   `json:"channel"`
	ChannelType string   `json:"channel_type"`
	EventTS     string   `json:"event_ts"`
	Message     *message `json:"message"`
}

// delivery is what parseDelivery has checked: the channel, the message the change is about, and
// the newest Slack time the delivery reports, which becomes the version.
type delivery struct {
	team        string // the workspace, whose rate limit hydration spends
	channel     string
	channelType string // as the body says; empty when it says nothing
	subject     message
	newest      string // a ts, the latest of the message's own times and the event's
}

// keys is the smallest part of a body the hub needs: the workspace's id. It is decoded on its own,
// and not through envelope, so that a body whose event this package would refuse is still
// attributable: it reaches its owner's queue and dies there as a dead letter, instead of being
// parked under the sentinel tenant as unreadable.
type keys struct {
	TeamID string `json:"team_id"`
}

// DeliveryKeys reads the workspace's id out of a delivery, and nothing else.
//
// An Events API body also names the app (api_app_id), and that is deliberately not returned as
// the subscription key. One Slack app with one signing secret is installed in any number of
// workspaces, so the app id identifies no single registration: a subscription row records the
// workspace and leaves the registration id empty (SubscriptionFor), and the hub selects
// candidates by the workspace alone.
//
// Everything here is unauthenticated: the id says which rows are candidates and never which
// tenant this is.
func (p *Provider) DeliveryKeys(body []byte, _ provider.Header) (provider.DeliveryKeys, error) {
	var k keys
	if err := decode(body, &k); err != nil {
		return provider.DeliveryKeys{}, err
	}
	if !validID(k.TeamID) {
		return provider.DeliveryKeys{}, badDelivery("the team id is missing or is not an identifier")
	}
	return provider.DeliveryKeys{Workspace: k.TeamID}, nil
}

// Parse turns a verified delivery into its changes: one for a message somebody wrote or edited,
// and none for a subtype this package ignores by name. Anything else is refused.
//
// It runs in the worker, on the stored bytes.
func (p *Provider) Parse(body []byte) ([]provider.Change, error) {
	d, skip, err := parseDelivery(body)
	if err != nil || skip {
		return nil, err
	}
	return []provider.Change{{
		ExternalID: externalID(d.channel, d.subject.TS),
		// Every change this package makes is an upsert. v0.1 sends no tombstone, and the one
		// event that would be one (message_deleted) is dropped before it is stored (Ignored),
		// and refused here if one was stored anyway.
		Op: record.OpUpsert,
		// The delivery's own bytes, cloned: the accept path's buffer is not this slice's to keep,
		// and Hydrate and Degrade read the payload back.
		Payload: bytes.Clone(body),
	}}, nil
}

// parseDelivery decodes a body and checks everything this package will read out of it. It is the
// one place that does, so Parse, Hydrate and Degrade cannot disagree about what a delivery says.
// skip is true for a subtype that is ignored by name, and the delivery is then empty.
func parseDelivery(body []byte) (d delivery, skip bool, err error) {
	var env envelope
	if err := decode(body, &env); err != nil {
		return delivery{}, false, err
	}
	switch env.Type {
	case typeEventCallback:
	case typeAppRateLimit:
		// Slack telling the app it is dropping events for this workspace. It is not a change,
		// and it is the one notice an operator most needs to see, so it is a dead letter by name.
		return delivery{}, false, badDelivery("Slack reports that it is rate limiting this app's events")
	default:
		// The type is a stranger's text, so it is not quoted. An operator reading the dead letter
		// has the stored body.
		return delivery{}, false, badDelivery("the envelope type is missing, or is not one this provider handles")
	}
	if !validID(env.TeamID) {
		return delivery{}, false, badDelivery("the team id is missing or is not an identifier")
	}
	ev := env.Event
	if ev == nil || ev.Type != typeMessage {
		return delivery{}, false, badDelivery("the event is missing, or is not a message")
	}
	if ignored[ev.Subtype] {
		return delivery{}, true, nil
	}
	if !validID(ev.Channel) {
		return delivery{}, false, badDelivery("the channel id is missing or is not an identifier")
	}
	if ev.ChannelType != "" {
		if _, ok := audiences[ev.ChannelType]; !ok {
			return delivery{}, false, badDelivery("the channel type is not one this provider handles")
		}
	}

	subject := ev.message
	times := []string{ev.EventTS}
	switch {
	case ev.Subtype == subtypeChanged:
		if ev.Message == nil {
			return delivery{}, false, badDelivery("a message_changed event carries no message")
		}
		subject = *ev.Message
		// The event's own ts is when the edit happened, which is what moves the version of an
		// edit even when the edited message carries no edited.ts of its own.
		times = append(times, ev.TS)
	case content[ev.Subtype]:
	default:
		return delivery{}, false, badDelivery("the message subtype is not one this provider handles")
	}
	if subject.Type != "" && subject.Type != typeMessage || !content[subject.Subtype] {
		return delivery{}, false, badDelivery("the edited message is not one this provider handles")
	}
	if _, ok := parseTS(subject.TS); !ok {
		return delivery{}, false, badDelivery("the message ts is missing or is not a Slack timestamp")
	}
	if subject.ThreadTS != "" {
		if _, ok := parseTS(subject.ThreadTS); !ok {
			return delivery{}, false, badDelivery("the thread ts is not a Slack timestamp")
		}
	}
	if subject.User != "" && !validID(subject.User) {
		return delivery{}, false, badDelivery("the user id is not an identifier")
	}
	if subject.BotID != "" && !validID(subject.BotID) {
		return delivery{}, false, badDelivery("the bot id is not an identifier")
	}
	if subject.Edited != nil {
		times = append(times, subject.Edited.TS)
	}

	newest := subject.TS
	for _, ts := range times {
		if ts == "" {
			continue // a time the delivery does not carry, which is not a refusal
		}
		if _, ok := parseTS(ts); !ok {
			return delivery{}, false, badDelivery("a time is not a Slack timestamp")
		}
		// Every ts that reaches here is ten digits, a dot and six digits, so byte order is the
		// order of the times. That is the same promise VersionOrder makes to the pipeline.
		if ts > newest {
			newest = ts
		}
	}
	return delivery{team: env.TeamID, channel: ev.Channel, channelType: ev.ChannelType, subject: subject, newest: newest}, false, nil
}

// deletedMarker is the cheap discriminator Ignored looks for before it decodes anything.
var deletedMarker = []byte(`"` + subtypeDeleted + `"`)

// deletion is the part of a body Ignored reads: the envelope type and the event's type and
// subtype, and nothing of the message.
type deletion struct {
	Type  string `json:"type"`
	Event *struct {
		Type    string `json:"type"`
		Subtype string `json:"subtype"`
	} `json:"event"`
}

// Ignored reports a message_deleted event, which this provider never stores
// (provider.Ignorer). Slack sends one for every deletion in every conversation the app is in,
// with no way to opt out, and its previous_message is the text that was deleted: keeping that
// body would keep, in the outbox, exactly what its author removed. v0.1 produces no tombstone
// (ADR 4, decision 5), so there is nothing to deliver either, and the maintainer decided on
// 2026-11-29 that a deletion is ignored and counted rather than dead-lettered (ADR 18, decision
// 6). The hub answers it 2xx, writes it nowhere, and logs one line that names the event and
// nothing of the body.
//
// It runs on every delivery before anything is verified, so it is cheap first: a body without
// the quoted word message_deleted is not one, and costs one search. That search is a cost guard:
// the only body it turns away that the decode would not is one that spells the subtype with a
// \u escape, which Slack's own encoder never writes for an ASCII letter, so it changes no answer
// for a delivery Slack sent, and a mutation that removes it survives (Handshake's marker is the
// same). Only a JSON object that is an
// event_callback whose event is a message of exactly that subtype is ignored; a message whose
// text quotes the word is stored as usual.
func (p *Provider) Ignored(body []byte) (string, bool) {
	if !bytes.Contains(body, deletedMarker) {
		return "", false
	}
	var d deletion
	if err := decode(body, &d); err != nil {
		return "", false
	}
	if d.Type != typeEventCallback || d.Event == nil || d.Event.Type != typeMessage || d.Event.Subtype != subtypeDeleted {
		return "", false
	}
	return subtypeDeleted, true
}

// externalID is a message's identity in the record format's namespaced form:
// "slack:{channel}:{ts}". Slack identifies a message by its channel and its ts, and both are the
// same for every version of it, which is what the outbox and the ledger key on. It is built from
// those two and nothing else, and both have been held to a grammar with no colon in it, so the
// string has exactly the two colons the architecture's example shows.
func externalID(channel, ts string) string { return Key + ":" + channel + ":" + ts }

// parseTS reads one of Slack's message timestamps, ten digits of epoch seconds, a dot, and six
// digits, which is how Slack writes every ts ("1355517523.000005"), and returns its second. The
// part after the dot is not a fraction of a second in any sense a reader may rely on (it is what
// makes the ts unique in its channel), but it is six digits wide, always, which is what makes two
// of them compare by their bytes.
//
// Ten digits of seconds is every moment from 2001-09-09 to 2286-11-20, which covers every message
// Slack has ever had. A ts outside that is refused rather than read, so that every version this
// package mints is the same width.
func parseTS(s string) (time.Time, bool) {
	if len(s) != 17 || s[10] != '.' || !digits(s[:10]) || !digits(s[11:]) || s[0] == '0' {
		return time.Time{}, false
	}
	var sec int64
	for i := range 10 {
		sec = sec*10 + int64(s[i]-'0')
	}
	// The time is the seconds alone. The six digits after the dot keep two messages of one
	// second apart in one channel; reading them as microseconds would put a precision into
	// occurred_at that Slack never promised.
	return time.Unix(sec, 0).UTC(), true
}

// decode reads one JSON object out of body and nothing else.
//
// Three refusals matter. Bytes that are not UTF-8 are refused before the decoder sees them,
// because encoding/json rewrites them to U+FFFD and would make two different deliveries one.
// Anything after the object is refused, because a body with a second document in it is not a
// delivery. And the decoder's own message is dropped, because it quotes the input.
func decode(body []byte, into any) error {
	if !utf8.Valid(body) {
		return badDelivery("the body is not UTF-8")
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	if err := dec.Decode(into); err != nil {
		return badDelivery("the body is not the JSON object a delivery is")
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return badDelivery("the body carries more than one document")
	}
	return nil
}

func digits(s string) bool {
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return s != ""
}

// validID reports whether s is one of Slack's own identifiers as this package will use it: 1 to
// maxID of A-Z and 0-9.
//
// It is narrow on purpose, and it is never relaxed into cleaning. A channel id becomes part of an
// external id and of a scope id, which the record format compares and never reads, so removing a
// character from one would give one entity two identities; and a user or channel id becomes a
// query parameter of a request to Slack. An id this refuses is a refusal, not something to encode
// around.
func validID(s string) bool {
	if s == "" || len(s) > maxID {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < 'A' || c > 'Z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}
