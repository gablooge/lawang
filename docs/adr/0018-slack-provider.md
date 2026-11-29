# 18. The Slack provider: a receive time on the request, a scope that is the conversation, and a version that is the ts

Status: accepted, 2026-11-29 (backlog item B15).

## Context

B15 builds the second provider. The backlog item names the Events API, the URL challenge
(signature-checked when a signing secret is set), the replay window, channels and DMs as scopes,
mrkdwn links unwrapped before masking, hydration and normalizer goldens, and its "Done when" adds
that **a DM's scope is the conversation, never a flag**. Four questions had to be settled first:
where the replay window gets "now" from (issue #15 carries the question from the review of B06,
#47), what a Slack subscription row is, what a Slack scope is, and how a Slack version is spelled
for the pipeline ([ADR 12](0012-ledger-supersede-masking.md) decision 1).

**Everything below was checked against Slack's published documentation, not against a live
workspace.** B15 is not a "(needs you)" item and no live run was made: every fixture under
`internal/provider/slack/testdata` is synthesized from the documentation, and
`testdata/README.md` lists what a recording (B20) can confirm or contradict.

## Decision

### 1. The receive time is a field of the request, stamped by the edge

`provider.Request` gains `ReceivedAt time.Time`. The edge (`internal/ingress`) reads its own clock
once the body is whole and puts it there; `ingress.Options.Now` is that clock, `time.Now` by
default. Slack's `Verify` compares `X-Slack-Request-Timestamp` against it and against nothing
else.

This is what #47 left to this item. A window checked against a clock the provider reads itself
cannot be tested at its edges without faking time for the whole process, so "five minutes
exactly" and "five minutes and one second" would never get a test; on the request they are two
table rows (`TestVerifyRefusesAStaleOrFutureTimestamp`). It is the receiver's clock and never a
value from the delivery, and the zero time is a refusal, not "now". It is read after the body,
not when the handler starts, so a sender that trickles a captured body in is judged by when it
finished, which is the stricter reading. HubSpot v3 (B18) has a window too and gets it for free.

The window is Slack's own: five minutes either side, inclusive, in whole seconds because that is
what the header carries. A timestamp from the future is refused like one from the past, as
Slack's own check does.

### 2. A delivery is looked up by its workspace, and the row records no registration id

A Slack app has one request URL and one signing secret and is installed in any number of
workspaces. Every Events API body names the workspace (`team_id`) and the app (`api_app_id`), and
nothing narrower that Lawang registered. So `DeliveryKeys` returns the team id as `Workspace` and
nothing as `Subscription`, and `slack.SubscriptionFor` builds the one row shape: `Resource` and
`Workspace` are the team id, `External` is empty, `Secret` is the app's signing secret.

`External` is empty on purpose. Migration 00006 allows one row per tenant per registration id
([ADR 15](0015-clickup-provider.md) decision 3), and one app serves every workspace a tenant
connects, so recording the app id there would refuse a tenant's second workspace.
`TestWorkspacesAndTenantsResolveToThemselves` connects two through one app. The hub's
workspace lookup matches a row with no registration id, which is the case it was written for.

The consequence, stated rather than discovered: **two tenants who connect one workspace through
one app both verify every delivery from it, and the hub parks it as ambiguous**, which is exactly
what [ADR 11](0011-hub-resolution.md) decision 5 says it must do. Two tenants on one workspace
each use an app of their own, whose signing secrets differ.

### 3. Every conversation's scope is `slack:channel:{id}`, a direct message's included

`scopeFor` builds every Slack scope from the conversation id alone, with the container kind
`channel`, for a public channel, a private channel, a direct message and a group direct message.

**A DM's scope is the conversation, never a flag.** A DM is decided on its own id, and the people
who may see it are its members, which access sync (B23) pushes under that same scope. Nothing else
in the record marks it: not a "private" bit, not a `dm` kind a sink could read and act on, and not
a scope made of the author. `visibility.audience` says `direct`, and the audience is informational
and grants nothing ([ADR 4](0004-record-format-v1.md)). `TestADirectMessagesScopeIsTheConversation`
holds all three: the scope is the DM's own id, the record differs from a channel message's by
nothing but its conversation and its audience, and the scope does not name the author.

The kind is one word for all four, rather than `dm` for a direct message, for two reasons. Slack
names every conversation's id `channel` on the wire, a DM's included. And the kind of a
conversation is not fixed: a private channel can be made public and a group DM converted to a
private channel, each keeping its id. A scope that spelled the kind would change when the
conversation did, so every record in it would be re-delivered under a new id and access sync
would have to move every member to a new scope, for a conversation whose members had not
changed. [ADR 3](0003-scope-id-format.md) leaves the container kind to each provider, and lists
`dm` only as an example of the open set.

The audience comes from the event's `channel_type` (`channel` and `group` are `group`, `im` and
`mpim` are `direct`), and from `conversations.info` when the event does not carry one, which is
the case for an edit (`message_changed`). A `channel_type` outside those four is refused rather
than guessed at.

### 4. The version is the ts, declared lexical

A Slack message is identified by its channel and its `ts`, so the external id is
`slack:{channel}:{ts}`, the form architecture section 6 already shows. The version is the newest
Slack time the delivery reports: the message's `ts`, its `edited.ts`, and for an edit the event's
own `ts`, and `event_ts`. An edit therefore moves the version, which is what ADR 4 decision 7 asks
of a normalizer, even when the edited message carries no `edited.ts` of its own.

Every `ts` is ten digits of seconds, a dot and six digits, and `parseTS` refuses anything else, so
every version this package mints is seventeen bytes and their byte order is their time order. That
is `provider.VersionOrderLexical`. ADR 12 decision 1 calls a lexical declaration the provider's
promise and not the pipeline's proof, and here the proof is in the provider: no version of another
width can be minted. Re-spelling the ts as a decimal (dropping the dot) would let the pipeline
prove it too, and was not done because the version a sink sees would then no longer be the ts an
operator would look the message up by. Ten digits of seconds runs out in the year 2286.

`occurred_at` is the version's second. The six digits after the dot make a ts unique in its
channel and are not a fraction of a second anyone may rely on, so they are not read as one.

### 5. The URL challenge is echoed, and checked when a signing secret is configured

`Handshake` looks for the quoted word `"url_verification"` in a body of at most 4 KiB before it
decodes anything, since it runs on every delivery. It answers only a JSON object whose `type` is
exactly `url_verification`, with `{"challenge": ...}` as `application/json`, one of the three
answers Slack accepts. The challenge is a stranger's text echoed at this origin, so it is held to
1 to 256 of `A-Z a-z 0-9 - _` first. The deprecated verification `token` is never read.

When `slack.Options.SigningSecret` is set, the challenge must also carry a valid v0 signature
under it, inside the window by the provider's own clock (a challenge reaches no hub, so it has no
`ReceivedAt`), or the answer is 400 with nothing echoed. 401 is not available: the status table
keeps it for a delivery whose signature failed, and the edge refuses it from a handshake. With no
signing secret the challenge is echoed unchecked, which proves only that this endpoint echoes;
that is the roadmap's "signature-checked when a signing secret is set", and it is what lets an
operator set the request URL before the app's secret is configured. Deliveries are never checked
against this secret, only against their subscription row's.

### 6. What is parsed, what is ignored, and what is refused

`Parse` turns an `event_callback` whose event is a `message` into one change. The subtypes that are
content (none, `bot_message`, `me_message`, `thread_broadcast`, `file_share`) are a message; a
`message_changed` is the message it edits. **A closed set of subtypes is ignored**, producing no
change and no dead letter: the lines Slack writes about a channel (joins, leaves, topic, purpose,
name, archive, pins, `message_replied`), which a workspace subscribed to message events receives
whether it wants them or not, and which would otherwise bury the dead letters that matter.

**Everything else is refused as a dead letter**, and two refusals are deliberate:

- `message_deleted`. v0.1 produces no tombstone (ADR 4 decision 5), so a deletion cannot be
  delivered, and a message that has already reached a sink stays there. That is the one event an
  operator may need to act on at a sink by hand, so it is visible rather than ignored, as ClickUp's
  `taskDeleted` is (ADR 15 decision 6). The item that ships deletions turns it into a tombstone.
- `app_rate_limited`, Slack's notice that it is dropping this app's events for a workspace. It is
  not a change, and it is the notice an operator most needs to see.

### 7. Slack's mrkdwn is unwrapped in the normalizer, before masking

The masker reads text as people write it. Slack's wire form hides values from it: a phone number
somebody typed arrives as `<tel:5550101234|555-010-1234>`, and the masker masks the label while the
target, a bare digit run, is never a telephone number to it, by design (ADR 12 decision 5). So the
normalizer replaces every `<...>` sequence by its readable form and unescapes `&amp;`, `&lt;` and
`&gt;` before it builds the record, and masking, which runs after it, sees plain text. A
telephone link becomes its label alone, because its target is the same number in a spelling the
masker cannot recognize; a mail link becomes its address with the scheme removed; any other link
keeps both label and target, because the target may be the content. The full table is on
`unwrapMrkdwn`.

### 8. Slack is a `Degrader`, except where the audience is unknown

The event carries the channel, which is all the scope is made of, so a record built from the body
alone derives its scope, external id and version through the same functions as the hydrated one
and gets the same id (`TestADegradedMessageHasTheHydratedID`). What it lacks is the author's
display name. An edit carries no `channel_type`, and its audience then needs `conversations.info`;
the audience is not in the id, but a guessed audience is still a guess, so such a change returns
`provider.ErrCannotDegrade` and waits for hydration.

### 9. Hydration reads the author and, when needed, the conversation; never the history

`Hydrate` calls `users.info` for the author's display name (and `is_bot`, which also marks
`origin.automation`) and `conversations.info` only when the event did not say what kind of
conversation it is. It never calls `conversations.history` or `conversations.replies`, the two
methods Slack restricted in 2025 for commercially distributed apps outside the Marketplace
(issue #38): the text comes from the event, which Slack signed. An API answer about another user
or another conversation than the one asked for is refused. The rate limiter refuses rather than
waits, for the reason ClickUp's does, and defaults to 50 a minute, the floor of Slack's Tier 3.

## Consequences

- The limiter is a copy of ClickUp's refuse-not-wait bucket, not a shared one. Extracting it was
  left out because B14 was changing ClickUp's limiter (it gained `wait`) while this item was
  built; once both are merged, one package can hold the bucket.
- Nothing registers the provider in `cmd/lawang`. It has no `Registrar` until B19, so `/v1` could
  not connect a workspace, and a registered provider with no rows would only park every delivery.
- The record `kind` set (#52) is not short of anything Slack sends in v0.1: a message is
  `message`, and a canvas or a file would be `document` or `page`.
- What a live recording (B20) can contradict is listed in `internal/provider/slack/testdata/README.md`.
