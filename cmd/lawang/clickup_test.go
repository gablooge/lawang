package main

import (
	"context"
	"net/http/httptest"
	"testing"

	"github.com/gablooge/lawang/internal/config"
	"github.com/gablooge/lawang/internal/provider/clickup"
	"github.com/gablooge/lawang/internal/provider/clickup/clickuptest"
	"github.com/gablooge/lawang/internal/vault"
)

// TestServesClickUpUsesTheConfiguredAPIAndPublicURL. The compose stack (B27) points serve at a
// fake ClickUp through LAWANG_CLICKUP_API_URL; a provider built without it would send every
// tenant's token to api.clickup.com instead. The webhook endpoint it registers is the public base
// URL followed by the edge's path.
func TestServesClickUpUsesTheConfiguredAPIAndPublicURL(t *testing.T) {
	t.Parallel()
	fake := clickuptest.New("pk_serve_wiring", "9001")
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

	cfg := config.Config{ClickUpAPIURL: srv.URL, InsecureProviderAPIs: true, PublicBaseURL: "https://lawang.example.test"}
	cu, err := newClickUp(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	cred, err := vault.NewCredential(map[string]string{clickup.TokenField: "pk_serve_wiring"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cu.Register(context.Background(), "t_wiring", cred, nil); err != nil {
		t.Fatalf("Register against the configured API: %v", err)
	}
	hooks := fake.Webhooks()
	if len(hooks) != 1 || hooks[0].Endpoint != "https://lawang.example.test/ingress/clickup" {
		t.Errorf("the fake holds %v, want one webhook at the public base URL's /ingress/clickup", hooks)
	}
}
