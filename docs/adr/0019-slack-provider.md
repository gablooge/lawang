# 19. The Slack provider: a receive time on the request, a scope that is the conversation, and a version that is the ts

Status: accepted, 2026-11-29 (backlog item B15). Amended the same day after the first review of
pull request #83, with four decisions the maintainer made: one Slack app per deployment (decisions 2 and 5),
the scope of every conversation confirmed (decision 3), deletions ignored rather than
dead-lettered (decision 6), and a rate-limited hydration retried and never degraded, for every
provider (decision 9).

## Context

B15 builds the second provider. The backlog item names the Events API, the URL challenge
(signature-checked when a signing secret is set), the replay window, channels and DMs as scopes,
mrkdwn links unwrapped before masking, hydration and normalizer goldens, and its "Done when" adds
that **a DM's scope is the conversation, never a flag**. Four questions had to be settled first:
where the replay window gets "now" from (issue #15 carries the question from the review of B06,
issue #47), what a Slack subscription row is, what a Slack scope is, and how a Slack version is spelled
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

The URL challenge is judged by the same clock. `WebhookSource.Handshake` is handed the edge's
receive time beside the request, so a signed challenge (decision 5) is inside the window of the
moment the edge received it, and not of a clock the provider reads for itself; `slack.Options.Now`
paces the rate limiter and nothing else. The first version of this item could not pass it and
judged the challenge by the provider's clock, which architecture 3.1 says a replay window never
does.

The window is Slack's own: five minutes either side, inclusive, in whole seconds because that is
what the header carries. A timestamp from the future is refused like one from the past, as
Slack's own check does.

### 2. One Slack app per deployment; a delivery is looked up by its workspace, and the row records no registration id

**Decided by the maintainer, 2026-11-29: a deployment serves exactly one Slack app.** There is one
signing secret, `slack.Options.SigningSecret`, and it is that app's. A Slack app has one request
URL and one signing secret and is installed in any number of workspaces. Every Events API body names the workspace (`team_id`) and the app (`api_app_id`), and
nothing narrower that Lawang registered. So `DeliveryKeys` returns the team id as `Workspace` and
nothing as `Subscription`, and `slack.SubscriptionFor` builds the one row shape: `Resource` and
`Workspace` are the team id, `External` is empty, `Secret` is the app's signing secret.

`External` is empty on purpose. Migration 00006 allows one row per tenant per registration id
([ADR 15](0015-clickup-provider.md) decision 3), and one app serves every workspace a tenant
connects, so recording the app id there would refuse a tenant's second workspace.
`TestWorkspacesAndTenantsResolveToThemselves` connects two through one app. The hub's
workspace lookup matches a row with no registration id, which is the case it was written for.

The consequence, stated rather than discovered: with one app there is one secret, so **two
tenants who connect one workspace both verify every delivery from it**. That shape is refused, not
served:

- **At registration, by B19.** The registrar refuses a second tenant's registration of a workspace
  another tenant already holds, and it must prove the workspace's team id from Slack itself (the
  OAuth install's answer, or `auth.test` with the tenant's own token), never take it from the
  operator: otherwise a tenant that registers another tenant's team id makes every delivery from
  that workspace ambiguous, a cross-tenant denial of service
  ([#19](https://github.com/gablooge/lawang/issues/19#issuecomment-7250918257)).
- **Until B19 lands, by the hub.** Such a delivery is parked as ambiguous and stored under neither
  tenant, which is what [ADR 11](0011-hub-resolution.md) decision 2 (its table puts "two tenants"
  under an ambiguous owner) and decision 5 say it must be.
  `TestTwoTenantsOnOneWorkspaceThroughTheOneAppAreParked` holds it.

The earlier way out, an app per tenant with signing secrets that differ, is gone: decision 5
checks every challenge against the one secret, so a second app's request URL could never be
verified in the signed mode.

### 3. Every conversation's scope is `slack:channel:{id}`, a direct message's included

**Confirmed by the maintainer, 2026-11-29.** The scope is hashed into the record id (ADR 4), so this
is public contract from v0.1 on, and changing it later would re-key every Slack record.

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
under it, inside the window of the edge's receive time (decision 1), or the answer is 400 with
nothing echoed. **The secret is the one app's (decision 2, the maintainer's): the signed mode serves
exactly one Slack app**, so there is one secret to check a challenge against and no list. 401 is not available: the status table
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

**`message_deleted` is ignored and counted, and never stored (decided by the maintainer,
2026-11-29).** Slack sends it for every deletion in every conversation the app is in, with no way
to opt out, and its body carries the deleted text in `previous_message`. A dead letter would keep
exactly what its author removed, in the row an operator browses, and one dead letter per deletion
would bury the ones that matter. v0.1 produces no tombstone (ADR 4 decision 5), so there is
nothing to deliver either; a message that already reached a sink stays there until the item that
ships deletions turns this event into a tombstone.

It is dropped before anything is written, because the body is what must not be kept. ClickUp never
has to do this, since it is simply not registered for `taskDeleted` (ADR 15 decision 6); Slack
cannot be told not to send it. So the provider says so through a new optional capability,
`provider.Ignorer`, and the hub asks it first: an ignored delivery is answered 200 (the `Ignored`
verdict) and reaches neither the outbox nor the parked rows, whatever the hub found out about its
owner, since a delivery with no owner or an ambiguous one would otherwise be parked with its body.
Verification still runs where there is a candidate, so a forged deletion is still a 401. It is
counted in one log line naming the provider, the event and what was known about the owner, and
nothing of the body; there is no metric yet for it to go in (B25). `TestADeletedMessageIsStoredNowhere`
holds it on every route, and checks that the log line carries no message text. A deletion that
was stored before this change dead-letters in `Parse`, as before.

**Everything else is refused as a dead letter**, and one refusal is deliberate:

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

A telephone link with no label (Slack's clients always send one, a bot need not) has only its
target, and **it becomes `[phone]`, whatever the target: its number is dropped, and is not in the
redaction map.** No spelling the normalizer could give the bare target is one the masker catches in
every context. A national number like `5550101234` is a digit run the masker never masks. A global
number written as `+` and its digits was tried in round 1 of review and leaked in round 2: with the
`<` and `>` gone, the masker's boundary rule reads the link's neighbours, so
`call<tel:+15550101234>now` and two links back to back (`+15550101234+15550105678`) were not masked,
or only in part, and a `+` with thirteen digits is matched one digit short and refused even between
spaces. Padding does not fix the last case, and spelling the number in groups the masker would
always match means guessing where its groups go. The masker is not changed for this, because its
rules are shared by every provider (ADR 12 decision 5). A link Slack's own clients write keeps its
label, which the masker reads like any other text. `TestATelLinkWithNoLabelIsNeverInTheClear` runs
seven spellings through the real unwrapper and the real masker in sixteen contexts and finds no two
digits in a row in what survives; `TestSlacksLinksAreMaskedOnceUnwrapped` does the same for a
message that mixes every kind of link.

### 8. Slack is a `Degrader`, except where the audience is unknown

The event carries the channel, which is all the scope is made of, so a record built from the body
alone derives its scope, external id and version through the same functions as the hydrated one
and gets the same id (`TestADegradedMessageHasTheHydratedID`). What it lacks is the author's
display name. An edit carries no `channel_type`, and its audience then needs `conversations.info`;
the audience is not in the id, but a guessed audience is still a guess, so such a change returns
`provider.ErrCannotDegrade` and waits for hydration. A hydration refused by a rate limit is never
degraded at all (decision 9): Slack is busy then, not unreachable.

### 9. Hydration reads the author and, when needed, the conversation; never the history

`Hydrate` calls `users.info` for the author's display name (and `is_bot`, which also marks
`origin.automation`) and `conversations.info` only when the event did not say what kind of
conversation it is. It never calls `conversations.history` or `conversations.replies`, the two
methods Slack restricted in 2025 for commercially distributed apps outside the Marketplace
(issue #38): the text comes from the event, which Slack signed. An API answer about another user
or another conversation than the one asked for is refused.

The rate limiter is `internal/provider/ratelimit`, the bucket ClickUp uses too, and it is **keyed
by workspace**, because Slack's limits are per method, per workspace, per app: one workspace's
burst never spends another's allowance. It refuses rather than waits, for the reason ClickUp's
does, and defaults to 50 a minute for each workspace, the floor of Slack's Tier 3, covering both
methods together. A bucket that has refilled is dropped when the limiter reaches its bound of
keys, which changes no answer.

**A rate-limited hydration is retried and never degraded (decided by the maintainer, 2026-11-29,
as a pipeline rule for every provider).** The limiter's refusal, a 429 and an `ok: false` with
`ratelimited` are all `slack.ErrRateLimited`, which wraps `provider.ErrRateLimited`, and
`internal/pipeline` checks for it with `errors.Is` before it degrades: such a delivery walks the
retry ladder. A degraded record would have the hydrated record's id and version without the
author's name, and since the ledger skips an id it already holds, the name would be lost for that
version for good. Every other hydration error still degrades. ClickUp's limiter refusal and
ClickUp's own 429 wrap the same sentinel (the 429 is still `clickup.ErrAPI` too, which is what the
registrar reads); ClickUp is not a `Degrader`, so for it nothing changes but the error, and
`TestAClickUpRateLimitIsRetriedLikeAnyOtherFailure` holds a 429 and an outage to the same retry.

## Consequences

- One limiter package serves both providers (`internal/provider/ratelimit`): a single bucket for
  ClickUp, whose limit is per token, with its refuse and wait behaviour unchanged, and a bucket
  per workspace for Slack.
- `provider.ErrRateLimited` and `provider.Ignorer` are new at the provider interface, and
  `WebhookSource.Handshake` takes the receive time. A provider that wants neither does nothing.
- Nothing registers the provider in `cmd/lawang`. It has no `Registrar` until B19, so `/v1` could
  not connect a workspace, and a registered provider with no rows would only park every delivery.
- The record `kind` set (#52) is not short of anything Slack sends in v0.1: a message is
  `message`, and a canvas or a file would be `document` or `page`.
- What a live recording (B20) can contradict is listed in `internal/provider/slack/testdata/README.md`.
