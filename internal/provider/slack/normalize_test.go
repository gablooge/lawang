package slack_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gablooge/lawang/internal/provider"
	"github.com/gablooge/lawang/internal/provider/providertest"
	"github.com/gablooge/lawang/internal/provider/slack"
	"github.com/gablooge/lawang/internal/record"
)

var update = flag.Bool("update", false, "rewrite the files in testdata/golden")

func seal(t *testing.T, recs []record.Record) []record.Record {
	t.Helper()
	sealed := make([]record.Record, 0, len(recs))
	for i, r := range recs {
		s, err := r.Seal(slack.Key, testTenant)
		if err != nil {
			t.Fatalf("record %d does not seal: %v", i, err)
		}
		sealed = append(sealed, s)
	}
	return sealed
}

// normalized runs one delivery through the whole provider: parse, hydrate against the fake API,
// normalize, and seal for a tenant. Sealing is part of it on purpose, because an unsealed record
// cannot be marshalled and the golden files are the bytes a sink receives.
func normalized(t *testing.T, p *slack.Provider, body []byte) []record.Record {
	t.Helper()
	c, h := hydrate(t, p, body)
	recs, err := p.Normalize(h, c)
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	return seal(t, recs)
}

// The golden files pin the records a Slack delivery becomes: every field, the scope, the version,
// the id. Run with -update after a deliberate change and read the diff, because an id that moves
// re-keys everything already delivered. This is the normalizer line of B15's Done when.
//
// Every payload behind them is synthesized from Slack's documentation (testdata/README.md).
func TestNormalizeGolden(t *testing.T) {
	for _, name := range []string{"message_channel", "message_im", "message_changed", "thread_reply", "bot_message"} {
		t.Run(name, func(t *testing.T) {
			p, _ := newHydrating(t)
			got, err := json.MarshalIndent(normalized(t, p, fixture(t, "webhook_"+name+".json")), "", "  ")
			if err != nil {
				t.Fatalf("the records do not marshal: %v", err)
			}
			got = append(got, '\n')

			path := filepath.Join("testdata", "golden", name+".json")
			if *update {
				if err := os.WriteFile(path, got, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("%v (run with -update to create it)", err)
			}
			if !bytes.Equal(got, want) {
				t.Errorf("%s differs from what the normalizer produces.\n--- got\n%s\n--- want\n%s", path, got, want)
			}
		})
	}
}

// A direct message's scope is the conversation, never a flag. This is the second line of B15's
// Done when, and it is three statements:
//
//   - the scope is built from the DM's own conversation id, through the same function and the
//     same kind as a channel's, so access to it is decided by membership of that conversation;
//   - nothing in the record marks it private except the informational audience, which grants
//     nothing: there is no other field it could be in, and the scope does not name the author;
//   - two DMs are two scopes, and a DM and a channel with the same author are two scopes.
func TestADirectMessagesScopeIsTheConversation(t *testing.T) {
	p, _ := newHydrating(t)
	dm := normalized(t, p, fixture(t, "webhook_message_im.json"))[0]
	channel := normalized(t, p, fixture(t, "webhook_message_channel.json"))[0]

	want, err := record.ScopeID(slack.Key, slack.ContainerKindChannel, "D0PLACEDM1")
	if err != nil {
		t.Fatal(err)
	}
	if dm.Visibility.Scope != want || want != "slack:channel:D0PLACEDM1" {
		t.Fatalf("the DM is decided on %q, want its own conversation %q", dm.Visibility.Scope, want)
	}
	if dm.Container != (record.Container{Kind: slack.ContainerKindChannel, ID: "D0PLACEDM1"}) {
		t.Errorf("the DM lives in %+v, want the conversation", dm.Container)
	}
	if dm.Visibility.Audience != record.AudienceDirect || channel.Visibility.Audience != record.AudienceGroup {
		t.Errorf("audiences %q and %q, want direct for the DM and group for the channel",
			dm.Visibility.Audience, channel.Visibility.Audience)
	}
	// The same author wrote both, and the scope is not the author's.
	if dm.Author.ID != channel.Author.ID {
		t.Fatalf("premise: the two fixtures have one author, got %q and %q", dm.Author.ID, channel.Author.ID)
	}
	if dm.Visibility.Scope == channel.Visibility.Scope || strings.Contains(dm.Visibility.Scope, dm.Author.ID) {
		t.Errorf("the DM's scope %q is not its conversation's", dm.Visibility.Scope)
	}

	// Everything in the two records that is not about the conversation itself is the same shape:
	// no field carries a "private", "dm" or "direct" marker other than the audience. Compared on
	// the wire, which is what a sink reads, with the conversation-specific values taken out.
	strip := func(r record.Record) map[string]any {
		b, err := r.MarshalJSON()
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatal(err)
		}
		for _, k := range []string{"id", "external_id", "version", "occurred_at", "text", "meta"} {
			delete(m, k)
		}
		delete(m["visibility"].(map[string]any), "scope")
		delete(m["visibility"].(map[string]any), "audience")
		delete(m["container"].(map[string]any), "id")
		return m
	}
	a, b := strip(dm), strip(channel)
	aj, _ := json.Marshal(a)
	bj, _ := json.Marshal(b)
	if !bytes.Equal(aj, bj) {
		t.Errorf("the DM's record differs from a channel's by more than its conversation and audience:\n dm      %s\n channel %s", aj, bj)
	}

	// A group DM and a private channel are the same rule: their own id, kind channel.
	for _, tc := range []struct{ channelType, id string }{{"mpim", "G0PLACEMPIM"}, {"group", "G0PLACEPRIV"}} {
		body := messageEvent(`{"type":"message","channel":"` + tc.id + `","user":"U0PLACEBEN","text":"x","ts":"1752064245.000200","channel_type":"` + tc.channelType + `"}`)
		r := normalized(t, p, body)[0]
		if r.Visibility.Scope != "slack:channel:"+tc.id {
			t.Errorf("%s: scope %q", tc.channelType, r.Visibility.Scope)
		}
	}
}

// The degraded record of a message has the id the hydrated one would have had: the scope, the
// external id and the version come from the event, through the same functions, on both routes
// (ADR 4, decision 7). Only the author's name, which only users.info has, is missing.
func TestADegradedMessageHasTheHydratedID(t *testing.T) {
	for _, name := range []string{"webhook_message_channel.json", "webhook_message_im.json", "webhook_thread_reply.json", "webhook_bot_message.json"} {
		t.Run(name, func(t *testing.T) {
			p, _ := newHydrating(t)
			body := fixture(t, name)
			hydrated := normalized(t, p, body)[0]
			recs, err := p.Degrade(parseOne(t, p, body))
			if err != nil {
				t.Fatalf("Degrade: %v", err)
			}
			degraded := seal(t, recs)[0]
			if degraded.ID != hydrated.ID {
				t.Fatalf("the degraded record has id %s and the hydrated one %s", degraded.ID, hydrated.ID)
			}
			if degraded.Visibility != hydrated.Visibility || degraded.Text != hydrated.Text ||
				degraded.Author.ID != hydrated.Author.ID || degraded.Edges != hydrated.Edges {
				t.Errorf("the degraded record differs in more than the author's name:\n got  %+v\n want %+v", degraded, hydrated)
			}
		})
	}
}

// An edit carries no channel_type, so its audience needs conversations.info. The audience is not
// in the id, but a guessed audience is still a guess, so the edit waits for hydration rather than
// degrade.
func TestAnEditWaitsForHydrationToKnowItsAudience(t *testing.T) {
	p := newProvider(t)
	_, err := p.Degrade(parseOne(t, p, fixture(t, "webhook_message_changed.json")))
	if !errors.Is(err, provider.ErrCannotDegrade) {
		t.Fatalf("err = %v, want ErrCannotDegrade", err)
	}
}

// An edit is a new version of the message it edits: the same external id, a later version, a new
// record id, and the edited text. Without the version moving, the edit would mint the original's
// id and the ledger would skip it as a repeat.
func TestAnEditIsANewVersionOfTheMessage(t *testing.T) {
	p, _ := newHydrating(t)
	original := normalized(t, p, fixture(t, "webhook_message_channel.json"))[0]
	edited := normalized(t, p, fixture(t, "webhook_message_changed.json"))[0]
	if edited.ExternalID != original.ExternalID {
		t.Fatalf("the edit is %q and the original %q", edited.ExternalID, original.ExternalID)
	}
	if edited.Version != "1752064400.000300" || original.Version != "1752064245.000200" {
		t.Errorf("versions %q then %q, want the original's ts then the edit's", original.Version, edited.Version)
	}
	if edited.Version <= original.Version {
		t.Errorf("the edit's version %q does not sort after the original's %q", edited.Version, original.Version)
	}
	if edited.ID == original.ID {
		t.Error("the edit has the original's record id, so the ledger would skip it")
	}
	if edited.Text != "Placeholder text, as edited." {
		t.Errorf("the edit's text is %q", edited.Text)
	}
	// The edit happened in the channel the original is in, and the audience came from the API.
	if edited.Visibility != original.Visibility {
		t.Errorf("the edit is decided on %+v and the original on %+v", edited.Visibility, original.Visibility)
	}
	if !edited.OccurredAt.After(original.OccurredAt) {
		t.Errorf("the edit occurred at %v, not after the original's %v", edited.OccurredAt, original.OccurredAt)
	}
}

// An edit whose edited message carries no edited.ts is still a new version, because the event's own
// ts is when the change happened. And the version is always the newest time the delivery reports,
// whichever field carries it.
func TestTheVersionIsTheNewestTimeTheDeliveryReports(t *testing.T) {
	p := newProvider(t)
	for _, tc := range []struct{ name, inner, want string }{
		{"an ordinary message", `{"type":"message","channel":"C0GENERAL","user":"U0PLACEBEN","text":"x","ts":"1752064245.000200","channel_type":"channel"}`, "1752064245.000200"},
		{"a message whose event_ts is later", `{"type":"message","channel":"C0GENERAL","user":"U0PLACEBEN","text":"x","ts":"1752064245.000200","event_ts":"1752064245.000900","channel_type":"channel"}`, "1752064245.000900"},
		{"an edit with no edited.ts", `{"type":"message","subtype":"message_changed","channel":"C0GENERAL","ts":"1752064400.000300","channel_type":"channel","message":{"type":"message","user":"U0PLACEBEN","text":"x","ts":"1752064245.000200"}}`, "1752064400.000300"},
		{"an edit whose edited.ts is the latest", `{"type":"message","subtype":"message_changed","channel":"C0GENERAL","ts":"1752064400.000300","channel_type":"channel","message":{"type":"message","user":"U0PLACEBEN","text":"x","ts":"1752064245.000200","edited":{"ts":"1752064401.000000"}}}`, "1752064401.000000"},
		// Byte order is time order only at one width, which parseTS guarantees: across a change
		// in the leading digit, "1999999999" sorts below "2000000000" both ways.
		{"across a change in the leading digit", `{"type":"message","channel":"C0GENERAL","user":"U0PLACEBEN","text":"x","ts":"1999999999.999999","event_ts":"2000000000.000000","channel_type":"channel"}`, "2000000000.000000"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			recs, err := p.Degrade(parseOne(t, p, messageEvent(tc.inner)))
			if err != nil {
				t.Fatal(err)
			}
			if recs[0].Version != tc.want {
				t.Fatalf("version %q, want %q", recs[0].Version, tc.want)
			}
		})
	}
}

// A reply names its thread's parent; the parent of a thread, whose thread_ts is its own ts, names
// nothing, and an ordinary message names nothing.
func TestAReplyNamesItsThread(t *testing.T) {
	p, _ := newHydrating(t)
	reply := normalized(t, p, fixture(t, "webhook_thread_reply.json"))[0]
	if reply.Edges.ReplyParent != record.Ref("slack:C0GENERAL:1752064245.000200") {
		t.Errorf("the reply names %q", reply.Edges.ReplyParent)
	}
	for _, inner := range []string{
		`{"type":"message","channel":"C0GENERAL","user":"U0PLACEBEN","text":"x","ts":"1752064245.000200","thread_ts":"1752064245.000200","channel_type":"channel"}`,
		`{"type":"message","channel":"C0GENERAL","user":"U0PLACEBEN","text":"x","ts":"1752064245.000200","channel_type":"channel"}`,
	} {
		recs, err := p.Degrade(parseOne(t, p, messageEvent(inner)))
		if err != nil {
			t.Fatal(err)
		}
		if recs[0].Edges.ReplyParent != "" {
			t.Errorf("a message that is not a reply names %q", recs[0].Edges.ReplyParent)
		}
	}
}

// A bot's message is marked as automation, which the source says positively: the bot_message
// subtype, a bot_id, or a user the API says is a bot. A person's message is not marked, and false
// means no signal (ADR 4, decision 10).
func TestABotsMessageIsAutomation(t *testing.T) {
	p, api := newHydrating(t)
	if r := normalized(t, p, fixture(t, "webhook_bot_message.json"))[0]; !r.Origin.Automation {
		t.Error("a bot_message is not marked as automation")
	} else if r.Author != (record.Author{ID: "B0PLACEBOT", Display: "placeholder-deploy-bot"}) {
		t.Errorf("the bot's author is %+v", r.Author)
	}
	if r := normalized(t, p, fixture(t, "webhook_message_channel.json"))[0]; r.Origin.Automation {
		t.Error("a person's message is marked as automation")
	}
	api.set(func(f *fakeAPI) {
		f.usersBody = bytes.Replace(f.usersBody, []byte(`"is_bot": false`), []byte(`"is_bot": true`), 1)
	})
	if r := normalized(t, p, fixture(t, "webhook_message_channel.json"))[0]; !r.Origin.Automation {
		t.Error("a message by a user the API says is a bot is not marked as automation")
	}
}

// The text a record carries is what the author wrote, with Slack's mrkdwn unwrapped, so the masker
// that runs after the normalizer sees every value in it as a person writes it. The case that gives
// this teeth is the telephone link: Slack writes the number twice, once as typed and once as bare
// digits, and the masker never recognizes bare digits, so a record that kept the target would
// carry the number in the clear beside its own placeholder.
func TestMrkdwnIsUnwrappedBeforeMasking(t *testing.T) {
	p := newProvider(t)
	for _, tc := range []struct{ name, text, want string }{
		{"a link with a label", "see <https://example.com/r|the report>", "see the report (https://example.com/r)"},
		{"a bare link", "see <https://example.com/r>", "see https://example.com/r"},
		{"a link whose label is itself", "<https://example.com/r|https://example.com/r>", "https://example.com/r"},
		{"an escaped ampersand in a link", "<https://example.com/?a=1&amp;b=2|r>", "r (https://example.com/?a=1&b=2)"},
		{"a telephone link", "call <tel:5550101234|555-010-1234>", "call 555-010-1234"},
		// A label-less telephone link never passes a digit on, whatever its spelling: see
		// TestATelLinkWithNoLabelIsNeverInTheClear in internal/pipeline for why.
		{"a bare telephone link", "call <tel:+15550101234>", "call [phone]"},
		{"a bare telephone link with separators", "call <tel:+1-555-010-1234>", "call [phone]"},
		{"a bare national telephone link", "call <tel:5550101234>", "call [phone]"},
		{"a bare telephone link of eight digits", "call <tel:+12345678>", "call [phone]"},
		{"a bare telephone link of thirteen digits", "call <tel:+1555010123456>", "call [phone]"},
		{"a bare telephone link of fifteen digits", "call <tel:+123456789012345>", "call [phone]"},
		{"a bare telephone link with an extension", "call <tel:+15550101234;ext=12>", "call [phone]"},
		{"two bare telephone links back to back", "<tel:+15550101234><tel:+15550105678>", "[phone][phone]"},
		{"a bare telephone link glued to text", "call<tel:+15550101234>now", "call[phone]now"},
		{"an empty telephone link", "call <tel:>", "call "},
		{"the shortest telephone link", "<tel:1>", "[phone]"},
		{"a mail link", "write <mailto:ben@example.com|ben@example.com>", "write ben@example.com"},
		{"a mail link with a name", "write <mailto:ben@example.com|Ben>", "write Ben (ben@example.com)"},
		{"a bare mail link", "write <mailto:ben@example.com>", "write ben@example.com"},
		{"a user mention", "cc <@U0PLACEANA>", "cc @U0PLACEANA"},
		{"a user mention with a name", "cc <@U0PLACEANA|ana>", "cc @ana"},
		{"a channel mention", "in <#C0GENERAL>", "in #C0GENERAL"},
		{"a channel mention with a name", "in <#C0GENERAL|general>", "in #general"},
		{"here", "<!here> look", "@here look"},
		{"channel", "<!channel>", "@channel"},
		{"everyone", "<!everyone|everyone>", "@everyone"},
		{"a user group", "<!subteam^S0PLACE|@oncall> look", "@oncall look"},
		{"a date", "<!date^1392734382^{date_short}|Feb 18, 2014>", "Feb 18, 2014"},
		{"escaped angle brackets", "3 &lt; 4 &gt; 2", "3 < 4 > 2"},
		{"an escaped address in angle brackets", "&lt;ben@example.com&gt;", "<ben@example.com>"},
		{"an escape that is escaped", "&amp;lt;", "&lt;"},
		{"an unterminated sequence", "a <b c", "a <b c"},
		{"a closing bracket alone", "a > b", "a > b"},
		{"nothing to unwrap", "plain text", "plain text"},
		{"two sequences back to back", "<@U1><#C1>", "@U1#C1"},
		{"an escape before a sequence", "a &amp; b &lt;c&gt; <@U1> d &amp; e", "a & b <c> @U1 d & e"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			text, err := json.Marshal(tc.text)
			if err != nil {
				t.Fatal(err)
			}
			body := messageEvent(`{"type":"message","channel":"C0GENERAL","user":"U0PLACEBEN","text":` + string(text) + `,"ts":"1752064245.000200","channel_type":"channel"}`)
			recs, err := p.Degrade(parseOne(t, p, body))
			if err != nil {
				t.Fatal(err)
			}
			if recs[0].Text != tc.want {
				t.Fatalf("text %q, want %q", recs[0].Text, tc.want)
			}
		})
	}

	// The fixture, end to end: no control sequence and no bare telephone target survives.
	hp, _ := newHydrating(t)
	r := normalized(t, hp, fixture(t, "webhook_message_channel.json"))[0]
	if strings.ContainsAny(r.Text, "|") || strings.Contains(r.Text, "<http") || strings.Contains(r.Text, "&amp;") {
		t.Errorf("mrkdwn survived into the record: %q", r.Text)
	}
	if strings.Contains(r.Text, "5550101234") {
		t.Errorf("the telephone link's bare digits reached the record: %q", r.Text)
	}
}

// The conformance harness: the values real sources send in a name are cleaned before a record is
// built, so they never turn a real event into a dead letter. A Slack message has no title, so the
// harness's titles are planted where Slack puts its one line of content, the text, and the check
// is that they arrive there as written rather than as a refusal.
func TestNormalizeCleansWhatSlackSends(t *testing.T) {
	for _, c := range providertest.Cases() {
		t.Run(c.Name, func(t *testing.T) {
			p, api := newHydrating(t)
			name, err := json.Marshal(c.Display)
			if err != nil {
				t.Fatal(err)
			}
			api.set(func(f *fakeAPI) {
				f.usersBody = []byte(`{"ok":true,"user":{"id":"U0PLACEBEN","name":"x","profile":{"display_name":` + string(name) + `}}}`)
			})
			text, err := json.Marshal(c.Title)
			if err != nil {
				t.Fatal(err)
			}
			body := messageEvent(`{"type":"message","channel":"C0GENERAL","user":"U0PLACEBEN","text":` + string(text) + `,"ts":"1752064245.000200","channel_type":"channel"}`)
			recs := normalized(t, p, body) // seals, which is the check
			if want := record.CleanDisplay(c.Display); recs[0].Author.Display != want {
				t.Errorf("the display name is %q, want it cleaned to %q", recs[0].Author.Display, want)
			}
			if want := record.CleanText(c.Title); recs[0].Text != want {
				t.Errorf("the text is %q, want %q", recs[0].Text, want)
			}
		})
	}
}

// What Normalize refuses, by name, and never as a record built from somebody else's data.
func TestNormalizeRefuses(t *testing.T) {
	p, api := newHydrating(t)
	body := fixture(t, "webhook_message_channel.json")
	c, h := hydrate(t, p, body)

	if _, err := p.Normalize("not an object", c); !errors.Is(err, slack.ErrBadObject) {
		t.Errorf("a foreign object: %v", err)
	}
	if _, err := p.Normalize(slack.Object{}, c); !errors.Is(err, slack.ErrBadObject) {
		t.Errorf("the zero object: %v", err)
	}
	other := c
	other.ExternalID = "slack:C0GENERAL:1752064246.000200"
	if _, err := p.Normalize(h, other); !errors.Is(err, slack.ErrBadObject) {
		t.Errorf("another change's object: %v", err)
	}

	// The API's answer about somebody else is not who wrote this.
	api.set(func(f *fakeAPI) {
		f.usersBody = bytes.Replace(f.usersBody, []byte(`"id": "U0PLACEBEN"`), []byte(`"id": "U0SOMEONE"`), 1)
	})
	c, h = hydrate(t, p, body)
	if _, err := p.Normalize(h, c); !errors.Is(err, slack.ErrBadObject) {
		t.Errorf("a user object for another user: %v", err)
	}
}
