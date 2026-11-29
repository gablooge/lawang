package slack

import (
	"context"
	"errors"
	"fmt"

	"github.com/gablooge/lawang/internal/provider"
	"github.com/gablooge/lawang/internal/record"
	"github.com/gablooge/lawang/internal/tenancy"
)

// ErrBadObject reports a hydrated object that did not come from this provider's Hydrate, or one
// whose content Slack's API would not have returned. Like ErrBadDelivery it quotes nothing.
var ErrBadObject = errors.New("slack: bad object")

// audiences maps the channel_type Slack puts on a message event to the audience of its scope.
// The four values are the four kinds of conversation: a public channel, a private channel (which
// Slack still calls a group on the wire), a direct message and a group direct message
// (https://docs.slack.dev/reference/events/message/). A type outside this map is refused, because
// an audience is a statement about who is in a conversation and this package does not guess one.
//
// The audience is informational and grants nothing (ADR 4): it is NOT how a direct message is
// kept to its participants. That is the scope, which is the conversation itself (see scopeFor).
var audiences = map[string]record.Audience{
	"channel": record.AudienceGroup,
	"group":   record.AudienceGroup,
	"im":      record.AudienceDirect,
	"mpim":    record.AudienceDirect,
}

// user is the part of a Slack user object this package reads
// (https://docs.slack.dev/reference/objects/user-object/). The email address the profile may
// carry is deliberately not read: nothing in a record needs it, and it is the most personal thing
// in the answer.
type user struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	IsBot   bool   `json:"is_bot"`
	Profile struct {
		DisplayName string `json:"display_name"`
		RealName    string `json:"real_name"`
	} `json:"profile"`
}

// display is the name to show for the user: the name they chose to be shown by, then their real
// name, then their handle. It is cleaned by the caller, because all three are text somebody
// typed about themselves.
func (u user) display() string {
	for _, s := range []string{u.Profile.DisplayName, u.Profile.RealName, u.Name} {
		if s != "" {
			return s
		}
	}
	return ""
}

// conversation is the part of a Slack conversation object this package reads
// (https://docs.slack.dev/reference/objects/conversation-object/): what kind of conversation it is.
type conversation struct {
	ID        string `json:"id"`
	IsChannel bool   `json:"is_channel"`
	IsGroup   bool   `json:"is_group"`
	IsIM      bool   `json:"is_im"`
	IsMPIM    bool   `json:"is_mpim"`
}

// channelType is the conversation's kind in the vocabulary a message event uses, so that the
// hydrated route and the event's own field end in the same map. The direct kinds are tested first,
// because a group direct message is also is_group on older workspaces. Whether a channel is
// private is not read: a public and a private channel are the same audience, and the scope does
// not depend on either.
func (c conversation) channelType() (string, bool) {
	switch {
	case c.IsIM:
		return "im", true
	case c.IsMPIM:
		return "mpim", true
	case c.IsGroup:
		return "group", true
	case c.IsChannel:
		return "channel", true
	default:
		return "", false
	}
}

// Object is what Hydrate fetched: the author's user object when the message has a user, the
// conversation's kind when the event did not say it, and the delivery it was all fetched for. Its
// fields are unexported because only Normalize reads them, and because an Object a caller
// assembled by hand would be a second route to a record.
type Object struct {
	d           delivery
	author      *user
	channelType string // from the event when it said, from conversations.info when it did not
}

// VersionOrder says how this provider spells record.Record.Version: lexical, because every
// version is a Slack ts, ten digits of seconds, a dot and six digits, so they are all one width
// and their byte order is their time order.
//
// It is the provider's promise and not the pipeline's proof, which ADR 12 decision 1 says of every
// lexical declaration, so here is what holds it up. parseTS refuses any ts that is not exactly
// that shape, and every version is one of the times parseTS accepted (see version), so a version
// of another width cannot be minted. Re-spelling it as a decimal (dropping the dot) would let the
// pipeline prove it too; it was not done because the version a sink sees would then no longer be
// the ts that names the message in Slack, which is the one thing an operator holding a record
// would look it up by (ADR 19, decision 4).
func (p *Provider) VersionOrder() provider.VersionOrder { return provider.VersionOrderLexical }

// Hydrate fetches what the event does not carry: the author's user object, for the name to show,
// and the conversation's kind when the event does not say it (a message_changed event carries no
// channel_type). The text is not fetched: the event carries it, signed, and conversations.history
// is the method Slack restricts hardest (issue #38).
//
// It is the only place this package talks to Slack. It runs in the worker, never on the accept
// path, and it honours ctx.
func (p *Provider) Hydrate(ctx context.Context, t tenancy.ID, c provider.Change) (provider.Hydrated, error) {
	if _, err := tenancy.Parse(t.String()); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrBadObject, err) // fail closed: no tenant, no token
	}
	d, err := parsedFor(c)
	if err != nil {
		return nil, err
	}
	token, err := p.api.tokens.Token(ctx, t)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNoToken, err)
	}
	if token == "" {
		return nil, ErrNoToken
	}
	obj := Object{d: d, channelType: d.channelType}
	if d.subject.User != "" {
		u, err := p.api.user(ctx, d.team, token, d.subject.User)
		if err != nil {
			return nil, err
		}
		obj.author = &u
	}
	if obj.channelType == "" {
		conv, err := p.api.conversation(ctx, d.team, token, d.channel)
		if err != nil {
			return nil, err
		}
		if conv.ID != d.channel {
			// The kind of another conversation is not the kind of this one.
			return nil, fmt.Errorf("%w: the conversation the API returned is not the message's", ErrBadObject)
		}
		kind, ok := conv.channelType()
		if !ok {
			return nil, fmt.Errorf("%w: the conversation the API returned is of no kind this provider knows", ErrBadObject)
		}
		obj.channelType = kind
	}
	return obj, nil
}

// Normalize turns what Hydrate fetched into the record of one message.
//
// It does no I/O, and it cleans every field the record format refuses things in before it builds
// anything (record.CleanDisplay and record.CleanText). It cleans no identifier, ever.
func (p *Provider) Normalize(h provider.Hydrated, c provider.Change) ([]record.Record, error) {
	obj, ok := h.(Object)
	if !ok {
		return nil, fmt.Errorf("%w: not a slack.Object", ErrBadObject)
	}
	if obj.d.channel == "" {
		// The zero Object: nothing read a delivery to produce it, so it names no message.
		return nil, fmt.Errorf("%w: the object carries no message", ErrBadObject)
	}
	if externalID(obj.d.channel, obj.d.subject.TS) != c.ExternalID {
		return nil, fmt.Errorf("%w: the object is not this change's", ErrBadObject)
	}
	audience, ok := audiences[obj.channelType]
	if !ok {
		return nil, fmt.Errorf("%w: the conversation is of no kind this provider knows", ErrBadObject)
	}
	a := author(obj.d.subject)
	automation := obj.d.subject.Subtype == subtypeBotMessage || obj.d.subject.BotID != ""
	if obj.author != nil {
		// The API's own answer, and only when it is about the user the message names: a user
		// object for somebody else is not who wrote this.
		if obj.author.ID != obj.d.subject.User {
			return nil, fmt.Errorf("%w: the user the API returned is not the message's author", ErrBadObject)
		}
		a.Display = record.CleanDisplay(obj.author.display())
		automation = automation || obj.author.IsBot
	}
	r, err := messageRecord(obj.d, audience, a, automation)
	if err != nil {
		return nil, err
	}
	return []record.Record{r}, nil
}

// Degrade builds the record of a message from the event alone, when Hydrate could not reach Slack.
// The pipeline never asks it to for a rate limit (ErrRateLimited): Slack is busy then, not
// unreachable, and the delivery is retried and hydrated with its author's name instead.
//
// It can, because the event carries what the scope is made of: the channel. The scope comes from
// the same field through the same function (scopeFor) as the hydrated record's, and so do the
// external id and the version, so the degraded record of a version has the id the hydrated one
// would have had (ADR 4, decision 7). What it lacks is the author's name, which only users.info
// has: the author's id is still there.
//
// A message_changed event carries no channel_type, and the audience then needs conversations.info.
// The audience is not part of the id, but this package does not guess one, so such a change waits
// for hydration (provider.ErrCannotDegrade).
func (p *Provider) Degrade(c provider.Change) ([]record.Record, error) {
	d, err := parsedFor(c)
	if err != nil {
		return nil, err
	}
	audience, ok := audiences[d.channelType]
	if !ok {
		return nil, fmt.Errorf("%w: the event does not say what kind of conversation it is in", provider.ErrCannotDegrade)
	}
	automation := d.subject.Subtype == subtypeBotMessage || d.subject.BotID != ""
	r, err := messageRecord(d, audience, author(d.subject), automation)
	if err != nil {
		return nil, err
	}
	return []record.Record{r}, nil
}

// parsedFor parses a change's payload back and checks that it is this change's, for Hydrate and
// Degrade alike.
func parsedFor(c provider.Change) (delivery, error) {
	d, skip, err := parseDelivery(c.Payload)
	if err != nil {
		return delivery{}, err
	}
	if skip || externalID(d.channel, d.subject.TS) != c.ExternalID {
		// The stored payload is not this change's. Nothing good comes of building one message's
		// record and labelling it as another.
		return delivery{}, fmt.Errorf("%w: the payload is not this change's", ErrBadObject)
	}
	return d, nil
}

// messageRecord is the record of a message. Both routes to a record (Normalize and Degrade) build
// it here, so that the identity fields (external id, version, scope) cannot be computed two ways.
func messageRecord(d delivery, audience record.Audience, a record.Author, automation bool) (record.Record, error) {
	scope, err := scopeFor(d.channel)
	if err != nil {
		return record.Record{}, err
	}
	at, ok := parseTS(d.newest)
	if !ok {
		// Unreachable: parseDelivery accepted every time newest can be. Named rather than
		// ignored, because a version that is not a ts would break VersionOrder's promise.
		return record.Record{}, fmt.Errorf("%w: the version is not a Slack timestamp", ErrBadObject)
	}
	r := record.Record{
		Op:         record.OpUpsert,
		Kind:       record.KindMessage,
		ExternalID: externalID(d.channel, d.subject.TS),
		Version:    d.newest,
		OccurredAt: at,
		// A Slack message has no title, and inventing one from its first line would be content in
		// a field a sink shows as a heading.
		Title:      "",
		Text:       record.CleanText(unwrapMrkdwn(d.subject.Text)),
		Author:     a,
		Container:  record.Container{Kind: ContainerKindChannel, ID: d.channel},
		Visibility: record.Visibility{Scope: scope, Audience: audience},
		// origin.untrusted stays false: v0.1 sets it for no provider (architecture section 6),
		// and false means no signal, never "inside the tenant".
		Origin: record.Origin{Automation: automation},
	}
	// A reply names the thread it is in. The thread's parent has thread_ts equal to its own ts,
	// and is not a reply to itself.
	if d.subject.ThreadTS != "" && d.subject.ThreadTS != d.subject.TS {
		r.Edges.ReplyParent = record.Ref(externalID(d.channel, d.subject.ThreadTS))
	}
	return r, nil
}

// author is who the event says wrote the message: the user's id, or for a bot message with no
// user the bot's id and the name the bot posted under. The id is Slack's own and is never
// cleaned; the name is text somebody chose, and is.
func author(m message) record.Author {
	switch {
	case m.User != "":
		return record.Author{ID: m.User}
	case m.BotID != "":
		return record.Author{ID: m.BotID, Display: record.CleanDisplay(m.Username)}
	default:
		return record.Author{} // the source did not say, which the format allows
	}
}

// scopeFor is the one function that turns a Slack conversation id into a scope id, for every kind
// of conversation: slack:channel:{id}.
//
// # A direct message's scope is the conversation, never a flag
//
// A DM is decided on exactly what a channel is decided on, its own id, and the people who may see
// it are its members, which access sync pushes for that same scope (B23). There is no "private"
// bit, no "dm" marker that a sink could read and interpret, and no scope made of the author: the
// architecture's one rule, a person sees a record if they are a member of its scope, needs nothing
// else, and a flag beside it is the defect principle 9 names.
//
// The kind is "channel" for all four kinds of conversation, deliberately and not for want of a
// word. Slack names every conversation's id "channel" on the wire, a DM's included, and the kind
// of a conversation is not fixed: a private channel can be made public, and a group DM can be
// converted to a private channel, each keeping its id. A scope id that spelled the kind would
// change when the conversation did, every record in it would get a new id and supersede the old
// one, and access sync would have to move every member from one scope to another. The audience
// (direct or group) is what says what kind it is, and that is informational.
//
// Its error cannot happen today: parseDelivery holds the channel id to validID first, which is
// narrower than the scope id grammar in every direction. ScopeID owns the grammar (ADR 3), so the
// result stays checked.
func scopeFor(channelID string) (string, error) {
	scope, err := record.ScopeID(Key, ContainerKindChannel, channelID)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrBadObject, err)
	}
	return scope, nil
}
