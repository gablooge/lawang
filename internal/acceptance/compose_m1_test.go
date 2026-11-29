//go:build compose

package acceptance

import (
	"bytes"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/gablooge/lawang/internal/outbox"
	"github.com/gablooge/lawang/internal/provider/clickup"
	"github.com/gablooge/lawang/internal/record"
	"github.com/gablooge/lawang/internal/tenancy"
)

// The five lines of M1's "Done when" (docs/roadmap.md), against the compose stack: backlog item
// B27's "the M1 acceptance test runs against the compose stack with only Docker installed". Each
// test is its in-process twin in m1_test.go, asking the same questions of the same layers, with
// the stack's processes in place of the in-process wiring (compose_harness_test.go says what that
// changes). They run in order, on one stack, each with tenants of its own.

// Clause 1. A comment on a ClickUp task produces exactly two records at the sink.
func TestComposeACommentOnATaskProducesExactlyTwoRecordsAtTheSink(t *testing.T) {
	s := setupStack(t)
	a := s.connect("c1_a")
	defer s.strict()

	if got := s.deliverSigned(s.bodyFor(a), a.secret); got != http.StatusAccepted {
		t.Fatalf("the edge answered %d, want %d: the delivery was not stored", got, http.StatusAccepted)
	}
	s.wait("the delivery to reach a final state", s.oneRowDone)
	if rows := s.outboxRows(); len(rows) != 1 || rows[0].State != outbox.StateDelivered || rows[0].Tenant != a.id.String() {
		t.Fatalf("the outbox holds %+v, want one delivered row of %s", rows, a.id)
	}

	docs := s.docsAt(a.id)
	if len(docs) != 2 {
		t.Fatalf("got %d documents at the sink, want exactly 2: %+v", len(docs), docs)
	}
	task, comment := docs[0], docs[1]
	wantScope, err := record.ScopeID(clickup.Key, clickup.ContainerKindList, wantList)
	if err != nil {
		t.Fatalf("ScopeID: %v", err)
	}
	for _, c := range []struct{ what, got, want string }{
		{"the first document's kind", task.Kind, string(record.KindTask)},
		{"the first document's external id", task.ExternalID, clickup.Key + ":task:" + wantTask},
		{"the first document's scope", task.Visibility.Scope, wantScope},
		{"the first document's source", task.Source, clickup.Key},
		{"the second document's kind", comment.Kind, string(record.KindMessage)},
		{"the second document's external id", comment.ExternalID, clickup.Key + ":comment:" + wantComment},
		{"the second document's scope", comment.Visibility.Scope, wantScope},
		{"the comment's reply parent", comment.Edges.ReplyParent, clickup.Key + ":task:" + wantTask},
		{"the comment's container", comment.Container.ID, wantTask},
	} {
		if c.got != c.want {
			t.Errorf("%s is %q, want %q", c.what, c.got, c.want)
		}
	}
	if n := s.redactionCount(); n == 0 {
		t.Error("the redaction map is empty, so this delivery was never masked and the next assertions prove nothing")
	}
	for i, d := range docs {
		for _, planted := range []string{"@example.invalid", "555 0100"} {
			if strings.Contains(d.Text, planted) || strings.Contains(d.Title, planted) {
				t.Errorf("document %d reached the sink carrying %q", i, planted)
			}
		}
	}
	if n := s.apiCalls(a); n != 2 {
		t.Errorf("the worker made %d calls to the ClickUp API with the tenant's token (%v), want 2: the task and its comments",
			n, s.apiPaths(a)[a.apiBefore:])
	}
	if n := s.ledgerCount(); n != 2 {
		t.Errorf("the ledger holds %d records, want 2", n)
	}
	if st := s.sink(a.id); st.Calls != 1 {
		t.Errorf("the stub sink was called %d times, want once", st.Calls)
	}
}

// Clause 2. Re-sending the same webhook produces no new records, refused by the outbox for the same
// bytes and by the ledger for the same event spelled differently.
func TestComposeResendingTheSameWebhookProducesNoNewRecords(t *testing.T) {
	s := setupStack(t)
	a := s.connect("c2_a")
	defer s.strict()
	body := s.bodyFor(a)

	if got := s.deliverSigned(body, a.secret); got != http.StatusAccepted {
		t.Fatalf("the first delivery answered %d, want %d", got, http.StatusAccepted)
	}
	s.wait("the first delivery to reach a final state", s.oneRowDone)
	if rows := s.outboxRows(); len(rows) != 1 || rows[0].State != outbox.StateDelivered {
		t.Fatalf("the outbox holds %+v, want one delivered row", rows)
	}
	callsAfterFirst := s.apiCalls(a)
	sinkCallsAfterFirst := s.sink(a.id).Calls
	if got := s.preparedRecordCount(); got != 2 {
		t.Fatalf("the first delivery prepared %d records, want 2", got)
	}

	if got := s.deliverSigned(body, a.secret); got != http.StatusOK {
		t.Errorf("the identical re-send answered %d, want %d (a duplicate, stored once)", got, http.StatusOK)
	}
	if rows := s.outboxRows(); len(rows) != 1 {
		t.Errorf("after the identical re-send the outbox holds %d rows, want 1: %+v", len(rows), rows)
	}
	if got := s.apiCalls(a); got != callsAfterFirst {
		t.Errorf("the identical re-send reached the provider's API (%d calls, was %d)", got, callsAfterFirst)
	}

	respelled := append(bytes.Clone(body), '\n')
	if got := s.deliverSigned(respelled, a.secret); got != http.StatusAccepted {
		t.Fatalf("the respelled delivery answered %d, want %d: it is a new row by construction", got, http.StatusAccepted)
	}
	s.wait("the respelled delivery to be drained", func() bool {
		if s.preparedRecordCount() > 2 || s.sink(a.id).Calls > sinkCallsAfterFirst {
			return true
		}
		rows := s.outboxRows()
		if len(rows) != 2 {
			return len(rows) > 2
		}
		for _, r := range rows {
			if !done(r) {
				return false
			}
		}
		return true
	})
	for i, r := range s.outboxRows() {
		if r.State != outbox.StateDelivered || r.Attempts > 1 {
			t.Errorf("outbox row %d is %+v, want a delivered row on its first attempt", i, r)
		}
	}
	if got := s.apiCalls(a); got <= callsAfterFirst {
		t.Errorf("the ClickUp API was called %d times, %d after the first delivery: the respelled delivery was never hydrated",
			got, callsAfterFirst)
	}
	if got := s.preparedRecordCount(); got != 2 {
		t.Errorf("%d records have been prepared in all, want the 2 of the first delivery", got)
	}
	if got := s.sink(a.id).Calls; got != sinkCallsAfterFirst {
		t.Errorf("the sink was called %d times, %d after the first delivery: the re-send's records were offered again",
			got, sinkCallsAfterFirst)
	}
	if got := len(s.sink(a.id).Documents); got != 2 {
		t.Errorf("the sink holds %d documents, want 2", got)
	}
	if got := s.ledgerCount(); got != 2 {
		t.Errorf("the ledger holds %d records, want 2", got)
	}
}

// Clause 3. A crash between prepare and deliver re-drains into "already delivered" rather than a
// duplicate. The crash is the worker's request to the sink never coming back: the stub sink holds
// it, so the row stays prepared under the lease of a worker that, as far as the outbox can tell,
// died.
func TestComposeACrashBetweenPrepareAndDeliverReDrainsIntoAlreadyDelivered(t *testing.T) {
	s := setupStack(t)
	a := s.connect("c3_a")
	defer s.strict()
	s.hold(a.id)
	released := false
	defer func() {
		if !released {
			s.release(a.id)
		}
	}()

	if got := s.deliverSigned(s.bodyFor(a), a.secret); got != http.StatusAccepted {
		t.Fatalf("the edge answered %d, want %d", got, http.StatusAccepted)
	}
	s.wait("the delivery to be prepared and the sink call to die", func() bool {
		rows := s.outboxRows()
		return len(rows) == 1 && rows[0].State == outbox.StatePrepared && rows[0].Leased && s.sink(a.id).Calls == 1
	})
	if got := len(s.sink(a.id).Documents); got != 0 {
		t.Fatalf("%d documents reached the sink before the crash, want none", got)
	}
	if got := s.ledgerCount(); got != 2 {
		t.Fatalf("the ledger holds %d records after the prepare, want 2", got)
	}
	callsAtCrash := s.apiCalls(a)

	s.leaseExpired(a)
	s.wait("the row to be claimed again and leave the prepared state", func() bool {
		rows := s.outboxRows()
		return s.apiCalls(a) > callsAtCrash || (len(rows) == 1 && rows[0].State != outbox.StatePrepared)
	})
	if rows := s.outboxRows(); len(rows) != 1 || rows[0].State != outbox.StateDelivered {
		t.Errorf("the row is %+v after the re-drain, want one delivered row", rows)
	}
	if got := len(s.sink(a.id).Documents); got != 2 {
		t.Errorf("the sink holds %d documents, want the 2 the first commit stored", got)
	}
	if got := s.ledgerCount(); got != 2 {
		t.Errorf("the ledger holds %d records, want 2: the re-drain prepared the delivery a second time", got)
	}
	if got := s.apiCalls(a); got != callsAtCrash {
		t.Errorf("the ClickUp API was called %d times, %d before the re-drain: the re-drain re-hydrated", got, callsAtCrash)
	}
	st := s.sink(a.id)
	if st.Calls != 2 || len(st.Batches) != 2 {
		t.Fatalf("the sink was called %d times with %d batches, want 2: one that died and one that delivered", st.Calls, len(st.Batches))
	}
	if len(st.Batches[1]) != 2 || st.Batches[1][0] == st.Batches[1][1] {
		t.Errorf("the re-drain offered %v, want exactly the 2 distinct records the first commit stored", st.Batches[1])
	}
	if !slices.Equal(st.Batches[0], st.Batches[1]) {
		t.Errorf("the re-drain offered %v and the attempt that died offered %v", st.Batches[1], st.Batches[0])
	}

	// The worker that "died" comes back to a request that was dropped. Its own transitions carry a
	// lease that is no longer the row's, so the delivered row must stay as it is.
	s.release(a.id)
	released = true
	waitStable := s.outboxRows
	for range 20 {
		if rows := waitStable(); len(rows) != 1 || rows[0].State != outbox.StateDelivered {
			t.Fatalf("after the dropped request came back the row is %+v, want it still delivered", rows)
		}
		if st := s.sink(a.id); st.Calls != 2 {
			t.Fatalf("the sink was called %d times after the drop, want still 2", st.Calls)
		}
		s.sleep()
	}
}

// Clause 3, the other side of the crash. The receiver stored the batch and the answer never reached
// the worker: the worker died after the sink took the records and before it recorded them. The
// re-drain then offers the receiver records it already holds, and the sink's idempotency is what
// turns that into a no-op (architecture 3.2, step 7): the same two documents, nothing refused,
// nothing dead-lettered, the row delivered, and the batch offered again exactly as it was.
func TestComposeACrashAfterTheSinkStoredTheBatchReDrainsIntoANoOp(t *testing.T) {
	s := setupStack(t)
	a := s.connect("c3b_a")
	defer s.strict()
	s.holdAfterAccept(a.id)
	released := false
	defer func() {
		if !released {
			s.release(a.id)
		}
	}()

	if got := s.deliverSigned(s.bodyFor(a), a.secret); got != http.StatusAccepted {
		t.Fatalf("the edge answered %d, want %d", got, http.StatusAccepted)
	}
	s.wait("the batch to be stored at the receiver with its answer lost", func() bool {
		rows := s.outboxRows()
		st := s.sink(a.id)
		return len(rows) == 1 && rows[0].State == outbox.StatePrepared && rows[0].Leased && st.Calls == 1 && len(st.Documents) == 2
	})
	callsAtCrash := s.apiCalls(a)

	s.leaseExpired(a)
	s.wait("the row to be claimed again and leave the prepared state", func() bool {
		rows := s.outboxRows()
		return s.apiCalls(a) > callsAtCrash || (len(rows) == 1 && rows[0].State != outbox.StatePrepared)
	})
	if rows := s.outboxRows(); len(rows) != 1 || rows[0].State != outbox.StateDelivered {
		t.Errorf("the row is %+v after the re-drain, want one delivered row: a repeat the receiver already holds was not taken", rows)
	}
	st := s.sink(a.id)
	if len(st.Documents) != 2 {
		t.Errorf("the sink holds %d documents, want the same 2: the repeat was stored as something new", len(st.Documents))
	}
	if len(st.Rejected) != 0 {
		t.Errorf("the receiver refused the repeat: %s", st.Rejected)
	}
	if st.Calls != 2 || len(st.Batches) != 2 || !slices.Equal(st.Batches[0], st.Batches[1]) || len(st.Batches[1]) != 2 {
		t.Errorf("the sink was offered %v, want the same 2 records twice", st.Batches)
	}
	if got := s.ledgerCount(); got != 2 {
		t.Errorf("the ledger holds %d records, want 2", got)
	}
	if got := s.apiCalls(a); got != callsAtCrash {
		t.Errorf("the ClickUp API was called %d times, %d before the re-drain: the re-drain re-hydrated", got, callsAtCrash)
	}

	s.release(a.id)
	released = true
	for range 20 {
		if rows := s.outboxRows(); len(rows) != 1 || rows[0].State != outbox.StateDelivered {
			t.Fatalf("after the dropped request came back the row is %+v, want it still delivered", rows)
		}
		s.sleep()
	}
}

// Clause 4. A forged signature gets 401 and stores nothing, beside the honest control.
func TestComposeAForgedSignatureGets401AndStoresNothing(t *testing.T) {
	s := setupStack(t)
	a := s.connect("c4_a")
	defer s.strict()
	body := s.bodyFor(a)
	wrong := []byte("a-secret-the-fake-never-issued")
	// The last hex digit replaced by a different one. The fake issues a fresh secret per webhook,
	// so the correct signature is new on every run, and a fixed replacement digit would be the
	// correct one in one run out of sixteen (the in-process suite signs with a fixed secret and
	// never meets that).
	right := sign(a.secret, body)
	lastDigit := "0"
	if right[63] == '0' {
		lastDigit = "1"
	}

	for _, tc := range []struct{ name, signature string }{
		{"a signature over the right bytes with the wrong secret", sign(wrong, body)},
		{"a signature over the same event spelled differently", sign(a.secret, append(bytes.Clone(body), '\n'))},
		{"no signature at all", ""},
		{"a signature that is not hex", strings.Repeat("z", 64)},
		{"a correct signature with trailing rubbish", sign(a.secret, body) + "zz"},
		{"a correct signature of the right length but its last digit changed", right[:63] + lastDigit},
	} {
		var got int
		if tc.signature == "" {
			got = s.deliver(body)
		} else {
			got = s.deliver(body, tc.signature)
		}
		if got != http.StatusUnauthorized {
			t.Errorf("%s answered %d, want %d", tc.name, got, http.StatusUnauthorized)
		}
		if rows := s.outboxRows(); len(rows) != 0 {
			t.Fatalf("%s stored %+v, want nothing", tc.name, rows)
		}
	}
	for _, tc := range []struct {
		name       string
		signatures []string
	}{
		{"a correct signature and a forged one", []string{right, sign(wrong, body)}},
		{"a forged signature and a correct one", []string{sign(wrong, body), right}},
		{"the correct signature twice", []string{right, right}},
	} {
		if got := s.deliver(body, tc.signatures...); got != http.StatusUnauthorized {
			t.Errorf("%s answered %d, want %d", tc.name, got, http.StatusUnauthorized)
		}
		if rows := s.outboxRows(); len(rows) != 0 {
			t.Fatalf("%s stored %+v, want nothing", tc.name, rows)
		}
	}
	if got := len(s.sink(a.id).Documents); got != 0 {
		t.Errorf("%d documents reached the sink, want none", got)
	}

	if got := s.deliverSigned(body, a.secret); got != http.StatusAccepted {
		t.Fatalf("the honest control answered %d, want %d: the refusals above were not about the signature", got, http.StatusAccepted)
	}
	if rows := s.outboxRows(); len(rows) != 1 || rows[0].Tenant != a.id.String() {
		t.Fatalf("the honest delivery produced %+v, want one row owned by %s", rows, a.id)
	}
	s.wait("the honest delivery to reach a final state", s.oneRowDone)
}

// Clause 5. A webhook for an unknown workspace is parked, never routed; the same bytes are routed
// once a subscription records the webhook.
func TestComposeAWebhookForAnUnknownWorkspaceIsParkedAndNeverRouted(t *testing.T) {
	s := setupStack(t)
	a := s.connect("c5_a")
	b := s.connect("c5_b")
	defer s.strict()
	// A webhook id no subscription records, fresh for this run so that a second run on the same
	// stack does not find the first run's control subscription.
	unknownWebhook := "7fa3ec74-0000-4000-8000-" + randomHex(t, 6)
	registered := s.bodyFor(a)
	unknown := bytes.ReplaceAll(registered, []byte(a.webhook), []byte(unknownWebhook))
	if bytes.Equal(unknown, registered) {
		t.Fatal("the unknown delivery is the registered one, so this test proves nothing")
	}
	secretB := []byte("the-secret-of-the-control-subscription")

	if got := s.deliverSigned(unknown, a.secret); got != http.StatusOK {
		t.Fatalf("the edge answered %d, want %d", got, http.StatusOK)
	}
	rows := s.outboxRows()
	if len(rows) != 1 {
		t.Fatalf("the outbox holds %d rows, want exactly one parked row: %+v", len(rows), rows)
	}
	for _, c := range []struct{ what, got, want string }{
		{"the parked row's tenant", rows[0].Tenant, tenancy.Sentinel.String()},
		{"the parked row's state", rows[0].State, outbox.StateDead},
		{"the parked row's reason", rows[0].DeadReason, outbox.ParkNoOwner.String()},
	} {
		if c.got != c.want {
			t.Errorf("%s is %q, want %q", c.what, c.got, c.want)
		}
	}
	if rows[0].IsHead {
		t.Error("the parked row is the head of its key, so a worker would claim it")
	}

	if got := s.deliverSigned(registered, a.secret); got != http.StatusAccepted {
		t.Fatalf("the registered delivery answered %d, want %d", got, http.StatusAccepted)
	}
	s.wait("the drain to carry a legitimate delivery past the parked row", func() bool {
		return len(s.sink(a.id).Documents) >= 2 || s.doneFor(a.id)
	})
	if got := len(s.sink(a.id).Documents); got != 2 {
		t.Fatalf("the legitimate delivery put %d documents at the sink, want 2. outbox: %+v", got, s.outboxRows())
	}
	if got := len(s.sink(tenancy.Sentinel).Documents); got != 0 {
		t.Errorf("%d documents were delivered for the sentinel tenant, want 0: a parked delivery was drained", got)
	}
	if got := len(s.sink(b.id).Documents); got != 0 {
		t.Errorf("%d documents reached tenant B, want 0: a delivery crossed tenants", got)
	}
	parked := s.outboxRows()
	if len(parked) != 2 || parked[0].Tenant != tenancy.Sentinel.String() || parked[0].State != outbox.StateDead {
		t.Fatalf("the outbox is %+v, want the parked row unmoved and one delivered row", parked)
	}

	// The control: the same bytes, routed to B, once a subscription of B's records that webhook.
	s.register(b, unknownWebhook, secretB)
	if got := s.deliverSigned(unknown, secretB); got != http.StatusAccepted {
		t.Fatalf("the same delivery answered %d once its subscription existed, want %d", got, http.StatusAccepted)
	}
	s.wait("the once-unowned delivery to be delivered to its owner", func() bool {
		return len(s.sink(b.id).Documents) >= 2 || s.doneFor(b.id)
	})
	if got := len(s.sink(b.id).Documents); got != 2 {
		t.Fatalf("the once-owned delivery put %d documents at tenant B's sink, want 2. outbox: %+v", got, s.outboxRows())
	}
	if got := len(s.sink(a.id).Documents); got != 2 {
		t.Errorf("tenant A holds %d documents, want the 2 of its own delivery: a delivery crossed tenants", got)
	}
}
