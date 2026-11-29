package slack_test

import (
	"bytes"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/gablooge/lawang/internal/ingress"
)

// deletedText is the deleted message, as previous_message carries it. Every word of it is a
// placeholder, and none of it may reach the database or the log.
const deletedText = "placeholder deleted words, mail placeholder@example.com"

// deletedBody is a message_deleted event for teamID, as the Events API delivers one
// (https://docs.slack.dev/reference/events/message/message_deleted/): the deleted message's
// own text in previous_message.
func deletedBody(teamID string) []byte {
	return []byte(`{"type":"event_callback","team_id":"` + teamID + `","api_app_id":"A0PLACEHOLD","event":` +
		`{"type":"message","subtype":"message_deleted","hidden":true,"channel":"C0GENERAL",` +
		`"ts":"1752064400.000300","deleted_ts":"1752064245.000200","event_ts":"1752064400.000300",` +
		`"previous_message":{"type":"message","user":"U0PLACEBEN","text":"` + deletedText + `","ts":"1752064245.000200"},` +
		`"channel_type":"channel"},"event_id":"Ev0PLACEDEL1","event_time":1752064400}`)
}

// syncBuffer is a log destination the hub may write to from the test's goroutine.
type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

// A deletion is ignored and counted, not stored and not dead-lettered (the maintainer's decision
// of 2026-11-29, ADR 19 decision 6): it is answered 2xx, nothing reaches the outbox under any
// tenant or under the parked sentinel, and the one log line it leaves names the event and carries
// nothing of the message. That holds whatever the hub found out about the owner, because a
// delivery with no owner or an ambiguous one is parked WITH its body.
func TestADeletedMessageIsStoredNowhere(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		setup   func(*regEnv)
		team    string
		outcome string
	}{
		{"its owner verified it", func(e *regEnv) { e.register(tenantA, team1, secretA) }, team1, "outcome=verified"},
		{"nobody has connected the workspace", func(*regEnv) {}, team2, `outcome="no owner"`},
		{"two tenants connected the workspace", func(e *regEnv) {
			// A state the table refuses since B19, built anyway: see
			// TestTwoTenantsOnOneWorkspaceThroughTheOneAppAreParked.
			e.allowTwoTenantsOnOneWorkspace()
			e.register(tenantA, team1, secretA)
			e.register(tenantB, team1, secretA)
		}, team1, `outcome="ambiguous owner"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			logs := &syncBuffer{}
			e := setupRegistrationLogging(t, slog.New(slog.NewTextHandler(logs, nil)))
			tc.setup(e)

			if got := e.deliverBody(deletedBody(tc.team), secretA, signedAt); got != ingress.Ignored {
				t.Fatalf("verdict = %s, want ignored", got)
			}
			if rows := e.outbox(); len(rows) != 0 {
				t.Fatalf("a deletion left %d outbox rows, want none", len(rows))
			}
			out := logs.String()
			if !strings.Contains(out, "event=message_deleted") || !strings.Contains(out, tc.outcome) {
				t.Fatalf("the deletion was not counted in the log: %q", out)
			}
			for _, never := range []string{"placeholder deleted words", "placeholder@example.com", "U0PLACEBEN", "C0GENERAL"} {
				if strings.Contains(out, never) {
					t.Fatalf("the log line carries %q from the message: %q", never, out)
				}
			}
		})
	}
}

// A deletion is still verified where it can be: a forged one is the 401 it always was, and it
// stores nothing either.
func TestAForgedDeletionIsStillUnverified(t *testing.T) {
	t.Parallel()
	e := setupRegistration(t)
	e.register(tenantA, team1, secretA)
	if got := e.deliverBody(deletedBody(team1), secretB, signedAt); got != ingress.Unverified {
		t.Fatalf("verdict = %s, want unverified (401)", got)
	}
	if rows := e.outbox(); len(rows) != 0 {
		t.Fatalf("a forged deletion left %d outbox rows", len(rows))
	}
}

// Only a message event of exactly that subtype is a deletion. Anything that merely mentions the
// word is stored as usual, so a message cannot get itself dropped by quoting it.
func TestOnlyADeletionIsIgnored(t *testing.T) {
	p := newProvider(t)
	if event, ok := p.Ignored(deletedBody(team1)); !ok || event != "message_deleted" {
		t.Fatalf("Ignored(a deletion) = %q, %v", event, ok)
	}
	for name, body := range map[string][]byte{
		"a message":                      fixture(t, "webhook_message_channel.json"),
		"an edit":                        fixture(t, "webhook_message_changed.json"),
		"a message that quotes the word": []byte(`{"type":"event_callback","team_id":"T1","event":{"type":"message","text":"\"message_deleted\""}}`),
		"the word as another field":      []byte(`{"type":"event_callback","team_id":"T1","event":{"type":"message","channel_type":"message_deleted"}}`),
		"an edit of something deleted": []byte(`{"type":"event_callback","team_id":"T1","event":{"type":"message","subtype":"message_changed",` +
			`"message":{"type":"message","subtype":"message_deleted"}}}`),
		"a deletion that is not UTF-8":  bytes.Replace(deletedBody(team1), []byte("placeholder deleted"), []byte("placeholder \xff deleted"), 1),
		"the word as the envelope type": []byte(`{"type":"message_deleted","event":{"type":"message","subtype":"message_deleted"}}`),
		"another event of that subtype": []byte(`{"type":"event_callback","event":{"type":"reaction_added","subtype":"message_deleted"}}`),
		"no event":                      []byte(`{"type":"event_callback","subtype":"message_deleted"}`),
		"two documents":                 append(deletedBody(team1), []byte(`{}`)...),
		"bytes that are not UTF-8":      append([]byte("\xff"), deletedBody(team1)...),
		"nothing":                       nil,
	} {
		if event, ok := p.Ignored(body); ok {
			t.Errorf("%s: ignored as %q", name, event)
		}
	}
}
