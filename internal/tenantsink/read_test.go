package tenantsink_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/gablooge/lawang/internal/provider"
	"github.com/gablooge/lawang/internal/tenancy"
	"github.com/gablooge/lawang/internal/tenantsink"
	"github.com/gablooge/lawang/internal/vault"
)

// storedEntries are entries under the sink's key that something other than PUT could have
// written, the good ones and the ones the worker must refuse.
var storedEntries = []map[string]string{
	{"endpoint": "https://receiver.example.test/records?key=k", "token": "tok"},
	{"endpoint": "http://stub-sink:8080/records", "token": "tok"},
	{"endpoint": "https://receiver.example.test/records"},
	{"token": "tok"},
	{"endpoint": "ftp://receiver.example.test/records", "token": "tok"},
	{"endpoint": "https://user:pw@receiver.example.test/records", "token": "tok"},
	{"endpoint": "https://receiver.example.test/records#f", "token": "tok"},
	{"endpoint": "/records", "token": "tok"},
	{"endpoint": "https:///records", "token": "tok"},
	{"endpoint": "https://receiver.example.test", "token": "tok", "extra": "x"},
}

// TestReadIsTheRuleTheWorkerDeliversBy. GET /v1/sink judges an entry with Read, and the worker
// builds its sink only from what Read accepts. This holds the two to one verdict over every stored
// entry above and both settings of the switch, so the API can never show as a working sink one the
// worker halts, or the other way round.
func TestReadIsTheRuleTheWorkerDeliversBy(t *testing.T) {
	t.Parallel()
	v := localVault(t)
	ctx := context.Background()
	for i, fields := range storedEntries {
		c, err := vault.NewCredential(fields)
		if err != nil {
			t.Fatalf("entry %d: %v", i, err)
		}
		tenant := tenancy.ID(fmt.Sprintf("t_read_%d", i))
		if err := v.Store(ctx, tenant, provider.SinkKey, c); err != nil {
			t.Fatal(err)
		}
		for _, insecure := range []bool{false, true} {
			_, readErr := tenantsink.Read(c, insecure)
			_, sinkErr := newSinks(t, v, insecure).Sink(ctx, tenant)
			if (readErr == nil) != (sinkErr == nil) {
				t.Errorf("entry %v, insecure %v: Read says %v and the worker says %v", c.Names(), insecure, readErr, sinkErr)
			}
			if readErr != nil && !errors.Is(readErr, tenantsink.ErrInvalid) {
				t.Errorf("entry %v, insecure %v: Read refused with %v, want ErrInvalid", c.Names(), insecure, readErr)
			}
		}
	}
	// The corpus is not all one verdict, or the comparison would prove nothing.
	if _, err := tenantsink.Read(mustCredential(t, storedEntries[0]), false); err != nil {
		t.Fatalf("the first entry is meant to be a sink's: %v", err)
	}
	if _, err := tenantsink.Read(mustCredential(t, storedEntries[1]), false); err == nil {
		t.Fatal("plain http without the switch is meant to be refused")
	}
}

func mustCredential(t *testing.T, fields map[string]string) vault.Credential {
	t.Helper()
	c, err := vault.NewCredential(fields)
	if err != nil {
		t.Fatal(err)
	}
	return c
}
