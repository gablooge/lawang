package main

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/gablooge/lawang/internal/record"
	"github.com/gablooge/lawang/internal/sink"
)

// TestAHeldRequestCanBeStoredBeforeItIsDropped. The second crash the M1 suite needs: the receiver
// stored the batch and the answer never reached the worker. The records are held by the stub, the
// sender sees a request that never came back, and the batch sent again is taken as a repeat of
// what is already there, with nothing refused.
func TestAHeldRequestCanBeStoredBeforeItIsDropped(t *testing.T) {
	t.Parallel()
	srv, ctl := newSink(t)
	if rec := do(t, ctl, http.MethodPost, "/tenants/t_sink/hold?after=other", "", nil); rec.Code != http.StatusBadRequest {
		t.Errorf("an unknown hold option: %d, want 400", rec.Code)
	}
	if rec := do(t, ctl, http.MethodPost, "/tenants/t_sink/hold?after=accept", "", nil); rec.Code != http.StatusNoContent {
		t.Fatalf("hold: %d", rec.Code)
	}
	snk := httpSink(t, srv.URL+recordsPath, "sink-token")
	batch := []record.Record{rec(t, "stored")}
	done := make(chan error, 1)
	go func() {
		_, err := snk.Deliver(context.Background(), theTenant, batch)
		done <- err
	}()
	deadline := time.Now().Add(5 * time.Second)
	for len(state(t, ctl).Documents) != len(batch) {
		if time.Now().After(deadline) {
			t.Fatalf("the held request's records were never stored: %+v", state(t, ctl))
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case err := <-done:
		t.Fatalf("the held request was answered before its release: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if rec := do(t, ctl, http.MethodPost, "/tenants/t_sink/release", "", nil); rec.Code != http.StatusNoContent {
		t.Fatalf("release: %d", rec.Code)
	}
	var f *sink.Fault
	if err := <-done; !errors.As(err, &f) || f.Action != sink.ActionRetry {
		t.Errorf("the dropped request: %v, want a retrying Fault", err)
	}

	// The re-send: a repeat whose content matches, so nothing new and nothing refused.
	res, err := snk.Deliver(context.Background(), theTenant, batch)
	if err != nil || len(res.Rejected) != 0 {
		t.Errorf("the re-send: %+v, %v, want every record taken", res, err)
	}
	st := state(t, ctl)
	if len(st.Documents) != len(batch) || len(st.Rejected) != 0 || st.Calls != 2 {
		t.Errorf("after the re-send the state is %+v, want the same %d documents, nothing refused, 2 calls", st, len(batch))
	}
}
