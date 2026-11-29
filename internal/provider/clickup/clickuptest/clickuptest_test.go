package clickuptest_test

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gablooge/lawang/internal/provider/clickup/clickuptest"
)

func call(t *testing.T, srv *httptest.Server, token, method, path, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", token)
	}
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// TestEachAccountSeesAndChangesOnlyItsOwn. Two tenants' tokens are two accounts at one ClickUp:
// neither lists, registers on, updates or deletes what belongs to the other, and webhook ids and
// the one-webhook-per-endpoint rule span both, as they do at ClickUp.
func TestEachAccountSeesAndChangesOnlyItsOwn(t *testing.T) {
	t.Parallel()
	fake := clickuptest.New("token-a", "100")
	fake.AddAccount("token-b", "200")
	fake.AddAccount("", "300") // ignored
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)
	const hook = `{"endpoint":"https://lawang.example.test/ingress/clickup","events":["taskUpdated"]}`

	if code, body := call(t, srv, "token-b", http.MethodGet, "/api/v2/team", ""); code != 200 ||
		!strings.Contains(body, `"200"`) || strings.Contains(body, `"100"`) {
		t.Errorf("B lists %d %s, want its own workspace alone", code, body)
	}
	if code, _ := call(t, srv, "token-b", http.MethodPost, "/api/v2/team/100/webhook", hook); code != http.StatusUnauthorized {
		t.Errorf("B registering on A's workspace answered %d, want 401", code)
	}
	code, body := call(t, srv, "token-a", http.MethodPost, "/api/v2/team/100/webhook", hook)
	if code != 200 {
		t.Fatalf("A registering on its own workspace: %d %s", code, body)
	}
	var created struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal([]byte(body), &created); err != nil || created.ID == "" {
		t.Fatalf("no id in %s", body)
	}
	update := `{"endpoint":"https://lawang.example.test/ingress/clickup","events":["taskUpdated"],"status":"active"}`
	if code, _ := call(t, srv, "token-b", http.MethodPut, "/api/v2/webhook/"+created.ID, update); code != http.StatusNotFound {
		t.Errorf("B updating A's webhook answered %d, want 404", code)
	}
	if code, _ := call(t, srv, "token-b", http.MethodDelete, "/api/v2/webhook/"+created.ID, ""); code != http.StatusNotFound {
		t.Errorf("B deleting A's webhook answered %d, want 404", code)
	}
	if len(fake.Webhooks()) != 1 {
		t.Fatalf("A's webhook is gone after B's attempts: %v", fake.Webhooks())
	}

	code, body = call(t, srv, "token-b", http.MethodPost, "/api/v2/team/200/webhook", hook)
	if code != 200 || strings.Contains(body, `"`+created.ID+`"`) {
		t.Errorf("B registering on its own workspace: %d %s, want a webhook with an id of its own", code, body)
	}

	// The duplicate rule spans accounts: a second account that can see A's workspace still cannot
	// put a second webhook for the same endpoint on it.
	fake.AddAccount("token-c", "100")
	if code, _ := call(t, srv, "token-c", http.MethodPost, "/api/v2/team/100/webhook", hook); code != http.StatusBadRequest {
		t.Errorf("a second webhook for one endpoint on one workspace answered %d, want 400", code)
	}

	for _, token := range []string{"", "token-d"} {
		if code, _ := call(t, srv, token, http.MethodGet, "/api/v2/team", ""); code != http.StatusUnauthorized {
			t.Errorf("token %q answered %d, want 401", token, code)
		}
	}

	// A still deletes its own.
	if code, _ := call(t, srv, "token-a", http.MethodDelete, "/api/v2/webhook/"+created.ID, ""); code != 200 {
		t.Errorf("A deleting its own webhook answered %d", code)
	}
}
