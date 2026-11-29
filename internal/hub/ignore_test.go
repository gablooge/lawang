package hub_test

import (
	"log/slog"
	"strings"
	"testing"

	"github.com/gablooge/lawang/internal/hub"
	"github.com/gablooge/lawang/internal/ingress"
	"github.com/gablooge/lawang/internal/provider"
	"github.com/gablooge/lawang/internal/provider/fake"
)

// ignoresAll is the strict fake as a provider.Ignorer that ignores every delivery, under the
// event name it is given.
type ignoresAll struct {
	*fake.Provider
	event string
}

func (i ignoresAll) Ignored([]byte) (string, bool) { return i.event, true }

// ignoresAndPanics ignores every delivery and panics in Verify, which is the one route to the
// unverifiable park.
type ignoresAndPanics struct{ ignoresAll }

func (ignoresAndPanics) Verify(provider.Request, []byte) bool {
	panic("a provider package that should not have panicked")
}

// TestAnIgnoredEventIsStoredNowhere. A provider.Ignorer's event is answered 2xx and written
// nowhere, on every route the hub would otherwise have stored or parked it by, and each route is
// counted in one log line with what the hub had found out about the owner.
func TestAnIgnoredEventIsStoredNowhere(t *testing.T) {
	t.Parallel()
	ignoring := ignoresAll{fake.New(fake.DefaultKey), "deleted"}
	for _, tc := range []struct {
		name     string
		p        provider.Provider
		register func(*env)
		body     []byte
		outcome  string
	}{
		{"its owner verified it", ignoring, func(e *env) { e.register(tenantA, "W1", "W1", "S1", secretA) },
			delivery("W1", "S1", "1"), "outcome=verified"},
		{"nobody owns the workspace", ignoring, func(*env) {},
			delivery("W1", "S1", "1"), `outcome="no owner"`},
		{"two tenants verified it", ignoring, func(e *env) {
			e.register(tenantA, "W1", "W1", "", secretA)
			e.register(tenantB, "W1b", "W1", "", secretA)
		}, delivery("W1", "", "1"), `outcome="ambiguous owner"`},
		{"the provider cannot read its keys", ignoring, func(*env) {},
			[]byte(`{"type":"event","workspace":"W1","surprise":true}`), "outcome=unreadable"},
		{"verification panicked", ignoresAndPanics{ignoring}, func(e *env) { e.register(tenantA, "W1", "W1", "S1", secretA) },
			delivery("W1", "S1", "1"), "outcome=unverifiable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := setup(t)
			tc.register(e)
			logs := &lockedBuffer{}
			h, entry := e.hub(tc.p, hub.Options{Logger: slog.New(slog.NewTextHandler(logs, nil))})

			if got := e.accept(h, entry, signed(tc.body, secretA)); got != ingress.Ignored {
				t.Fatalf("verdict = %s, want ignored (200)", got)
			}
			e.wantNothingStored("an ignored event is written nowhere, parked rows included")
			out := logs.String()
			if !strings.Contains(out, "event=deleted") || !strings.Contains(out, tc.outcome) {
				t.Fatalf("the ignored delivery was not counted: %q", out)
			}
		})
	}
}

// A forged delivery of an ignored event is still the 401 every forgery is.
func TestAForgedIgnoredEventIsStillUnverified(t *testing.T) {
	t.Parallel()
	e := setup(t)
	e.register(tenantA, "W1", "W1", "S1", secretA)
	h, entry := e.hub(ignoresAll{fake.New(fake.DefaultKey), "deleted"}, hub.Options{})
	if got := e.accept(h, entry, signed(delivery("W1", "S1", "1"), secretB)); got != ingress.Unverified {
		t.Fatalf("verdict = %s, want unverified (401)", got)
	}
	e.wantNothingStored("a forgery stores nothing")
}

// The event name is the one value of the provider's that reaches the log line, so a name that is
// not the plain constant the contract promises is replaced rather than logged: one with a
// character outside a-z, 0-9 and '_', an empty one, and one longer than the bound. The bound
// itself and a real name are the controls, logged as they stand.
func TestAnIgnoredEventNameThatIsNotPlainIsNotLogged(t *testing.T) {
	t.Parallel()
	longest := strings.Repeat("a", hub.MaxEventNameInLog)
	for _, tc := range []struct {
		name, event string
		plain       bool
	}{
		{"a name with text in it", "Deleted: placeholder@example.com", false},
		{"an empty name", "", false},
		{"a name one byte over the bound", longest + "a", false},
		{"a name at the bound", longest, true},
		{"a real name", "message_deleted", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := setup(t)
			e.register(tenantA, "W1", "W1", "S1", secretA)
			logs := &lockedBuffer{}
			h, entry := e.hub(ignoresAll{fake.New(fake.DefaultKey), tc.event},
				hub.Options{Logger: slog.New(slog.NewTextHandler(logs, nil))})
			if got := e.accept(h, entry, signed(delivery("W1", "S1", "1"), secretA)); got != ingress.Ignored {
				t.Fatalf("verdict = %s, want ignored", got)
			}
			out := logs.String()
			replaced := strings.Contains(out, `event="(not a plain event name)"`)
			if tc.plain {
				if replaced || !strings.Contains(out, "event="+tc.event+" ") {
					t.Fatalf("a plain name %q was not logged as itself: %q", tc.event, out)
				}
				return
			}
			if !replaced {
				t.Fatalf("a name that is not plain (%q) was not replaced: %q", tc.event, out)
			}
			if tc.event != "" && strings.Contains(out, tc.event) {
				t.Fatalf("the log line carries the provider's text: %q", out)
			}
		})
	}
}
