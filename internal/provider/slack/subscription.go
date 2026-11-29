package slack

import (
	"errors"
	"fmt"

	"github.com/gablooge/lawang/internal/provider"
	"github.com/gablooge/lawang/internal/tenancy"
)

// ErrBadRegistration reports a registration this provider will not store. It names the field and
// never its value: one of the fields is a secret.
var ErrBadRegistration = errors.New("slack: bad registration")

// SubscriptionFor is the one shape a Slack registration may take, and the registrar of B19 builds
// its rows with it rather than filling a provider.Subscription by hand.
//
// A Slack app has one request URL and one signing secret, and it is installed in any number of
// workspaces: every delivery names the workspace it is from (team_id), and none names anything
// narrower that Lawang registered. So the row is:
//
//   - Resource and Workspace are the workspace (team) id. Workspace is what DeliveryKeys reads
//     and the hub looks candidates up by, and Resource is what hub.Subscriptions.Register upserts
//     on, so registering the same workspace again for the same tenant updates the row instead of
//     adding a second one.
//   - External is EMPTY, and the app id is deliberately not recorded there. The table allows one
//     row per tenant per registration id (migration 00006, ADR 15 decision 3), and one app serves
//     every workspace a tenant connects, so recording the app id would refuse a tenant's second
//     workspace. The hub's workspace lookup matches a row with no registration id, which is the
//     case that query was written for.
//   - Secret is the app's signing secret. It is the same for every workspace the app is in,
//     which is why two tenants connecting one workspace through ONE app both verify and the
//     delivery is parked as ambiguous: the hub refuses to guess, and the design of the second
//     tenant is to use an app of its own (ADR 11 decision 5, ADR 18 decision 2).
func SubscriptionFor(t tenancy.ID, teamID string, signingSecret []byte) (provider.Subscription, error) {
	if _, err := tenancy.Parse(t.String()); err != nil {
		return provider.Subscription{}, fmt.Errorf("%w: tenant: %w", ErrBadRegistration, err)
	}
	if !validID(teamID) {
		return provider.Subscription{}, fmt.Errorf("%w: the team id is missing or is not an identifier", ErrBadRegistration)
	}
	if len(signingSecret) == 0 {
		// An empty secret verifies nothing, so the row would answer 401 to every delivery it was
		// made for, and only Slack's own dashboard would show it.
		return provider.Subscription{}, fmt.Errorf("%w: the signing secret is empty", ErrBadRegistration)
	}
	return provider.Subscription{
		Tenant:    t,
		Provider:  Key,
		Resource:  teamID,
		Workspace: teamID,
		External:  "", // one app, many workspaces: see above
		Secret:    signingSecret,
	}, nil
}
