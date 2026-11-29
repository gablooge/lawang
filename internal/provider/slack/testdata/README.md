# Slack fixtures

**Every payload in this directory is synthesized from Slack's published documentation, not
recorded from a live workspace.** B15 is not a "(needs you)" item, so no workspace, token or
signing secret was used. The webhook bodies follow the
[Events API](https://docs.slack.dev/apis/events-api/), the
[url_verification](https://docs.slack.dev/reference/events/url_verification/),
[message](https://docs.slack.dev/reference/events/message/),
[message.im](https://docs.slack.dev/reference/events/message.im/) and
[message_changed](https://docs.slack.dev/reference/events/message/message_changed/) references, and
the API answers follow [users.info](https://docs.slack.dev/reference/methods/users.info/) and
[conversations.info](https://docs.slack.dev/reference/methods/conversations.info/). The signature
scheme is [Verifying requests from Slack](https://docs.slack.dev/authentication/verifying-requests-from-slack/),
whose own worked example `TestVerifyAcceptsTheDocumentedExample` reproduces.

**B20 lands one real Slack event at the sink**, and a recording from that run, scrubbed as
`CLAUDE.md` requires, replaces these and re-runs the golden tests. What a real recording may
change, and what to look at first:

- **whether a `message_changed` event ever carries `channel_type`.** The documentation's example
  has none, so an edit's audience comes from `conversations.info` and an edit cannot be degraded
  (ADR 19 decisions 3 and 8). If it does carry one, edits degrade too and the extra call goes;
- whether every `ts`, `thread_ts`, `edited.ts` and `event_ts` is ten digits, a dot and six digits.
  One that is not is a dead letter, by design, because the lexical version order rests on the
  width (ADR 19 decision 4);
- whether every id Slack sends (team, channel, user, bot) is uppercase letters and digits, which is
  the grammar `validID` holds them to; one that is not is a dead letter;
- whether a message in a channel shared with another organization, or on an Enterprise Grid
  install, carries the `team_id` its subscription row was registered with. `DeliveryKeys` reads only
  the envelope's `team_id`, so a different one is parked as unowned rather than misrouted;
- **whether the ignored subtypes are the whole of what Slack writes about a channel.** A subtype
  outside both closed sets is a dead letter, which is visible and safe, but a noisy one would be
  worth adding to the ignored set by name;
- what Slack sends in `text` for a message whose content is all blocks or attachments. The text
  is what the record carries, and the fallback text is what the documentation promises.

Every identifier, name and address here is an obvious placeholder (`T0PLACEHOLD`, `U0PLACEBEN`,
`example.com`, a `555-01xx` number), the verification token is the literal
`PLACEHOLDERVERIFICATIONTOKEN`, and the signing secret the tests use is a constant in the test
files. No value came from a real workspace, so nothing in this directory needs scrubbing; a
recording that replaces it does.
