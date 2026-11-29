package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gablooge/lawang/internal/config"
	"github.com/gablooge/lawang/internal/provider"
	"github.com/gablooge/lawang/internal/provider/clickup"
	"github.com/gablooge/lawang/internal/provider/clickup/clickuptest"
	"github.com/gablooge/lawang/internal/provider/slack"
	"github.com/gablooge/lawang/internal/vault"
)

// TestTheInsecureSwitchIsLoggedAtStart. The warning is the only trace an operator gets that
// tenants' tokens may travel in clear text, so it is one WARN naming the variable when the switch
// is on, and nothing when it is off.
func TestTheInsecureSwitchIsLoggedAtStart(t *testing.T) {
	t.Parallel()
	for _, on := range []bool{true, false} {
		var buf bytes.Buffer
		logger := slog.New(slog.NewJSONHandler(&buf, nil))
		warnInsecureProviderAPIs(config.Config{ClickUpAPIURL: "http://fake-clickup:8080", InsecureProviderAPIs: on}, logger)
		lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
		switch {
		case on && (len(lines) != 1 || !strings.Contains(lines[0], `"level":"WARN"`) ||
			!strings.Contains(lines[0], "LAWANG_INSECURE_PROVIDER_APIS")):
			t.Errorf("with the switch on the log is %q, want one WARN naming the variable", buf.String())
		case !on && buf.Len() != 0:
			t.Errorf("with the switch off the log is %q, want nothing", buf.String())
		}
	}
}

// TestTheRegistryBothRolesBuildAnnouncesTheInsecureSinkSwitch. serve and the worker both build
// their providers with newRegistry, and it is where LAWANG_INSECURE_SINKS is announced: one WARN
// naming the variable when it is on, nothing about it when it is off.
func TestTheRegistryBothRolesBuildAnnouncesTheInsecureSinkSwitch(t *testing.T) {
	t.Parallel()
	for _, on := range []bool{true, false} {
		var buf bytes.Buffer
		if _, err := newRegistry(config.Config{ClickUpAPIURL: config.DefaultClickUpAPIURL, InsecureSinks: on}, nil,
			slog.New(slog.NewJSONHandler(&buf, nil))); err != nil {
			t.Fatal(err)
		}
		n := strings.Count(buf.String(), "LAWANG_INSECURE_SINKS is true")
		switch {
		case on && (n != 1 || !strings.Contains(buf.String(), `"level":"WARN"`)):
			t.Errorf("with the switch on the log is %q, want one WARN naming the variable", buf.String())
		case !on && n != 0:
			t.Errorf("with the switch off the log is %q, want nothing about it", buf.String())
		}
	}
}

// TestSlackIsServedOnlyWithASigningSecret (ADR 20). Without the one Slack app's signing secret no
// workspace can be registered and no challenge checked, so the registry both roles build holds
// Slack only when LAWANG_SLACK_SIGNING_SECRET is set, and then as a registrar.
func TestSlackIsServedOnlyWithASigningSecret(t *testing.T) {
	t.Parallel()
	discard := slog.New(slog.NewTextHandler(io.Discard, nil))
	without, err := newRegistry(config.Config{ClickUpAPIURL: config.DefaultClickUpAPIURL}, nil, discard)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := without.Lookup(slack.Key); ok {
		t.Error("Slack is served with no signing secret")
	}
	with, err := newRegistry(config.Config{ClickUpAPIURL: config.DefaultClickUpAPIURL, SlackSigningSecret: "0123456789abcdef0123456789abcdef"}, nil, discard)
	if err != nil {
		t.Fatal(err)
	}
	e, ok := with.Lookup(slack.Key)
	if !ok {
		t.Fatal("Slack is not served with a signing secret")
	}
	if _, ok := e.Provider().(provider.Registrar); !ok {
		t.Error("the Slack provider served is not a registrar, so /v1 could not connect a workspace")
	}
	if _, ok := with.Lookup(clickup.Key); !ok {
		t.Error("ClickUp is no longer served beside Slack")
	}
}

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
	var logs bytes.Buffer
	cu, err := newClickUp(cfg, nil, slog.New(slog.NewJSONHandler(&logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	// serve builds ClickUp through this function, so the switch being on is announced here.
	if !strings.Contains(logs.String(), `"level":"WARN"`) || !strings.Contains(logs.String(), "LAWANG_INSECURE_PROVIDER_APIS") {
		t.Errorf("building serve's ClickUp with the insecure switch on logged %q, want the WARN", logs.String())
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
