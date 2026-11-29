// Package clickuptest is a strict fake of the part of ClickUp's API the registrar calls: the
// workspaces a token can see, and creating, updating and deleting a webhook. Tests import it; the
// program never does, the way internal/provider/fake is imported by tests only.
//
// It refuses what ClickUp refuses (a request without the token, a webhook it does not have) and,
// on purpose, one thing ClickUp does not document refusing: a second webhook on one workspace
// pointing at an endpoint that already has one. That is the duplicate a registrar that does not
// update in place would make, and a fake that accepted it would let such a registrar pass.
//
// It can hold more than one account (AddAccount), the way one ClickUp holds every tenant's: each
// token sees its own workspaces, and a webhook is updated or deleted only with the token that
// created it. Webhook ids and the duplicate rule span every account, as they do at ClickUp.
package clickuptest

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
)

// Webhook is one webhook the fake holds.
type Webhook struct {
	ID, Team, Endpoint string
	Events             []string
	// Secret is what the fake signs nothing with and hands back on create and update, the way
	// ClickUp does: a test signs a delivery with it. It is made up per webhook.
	Secret string //nolint:gosec // G117: a fake's secret, see above

	// owner is the token that created it, the only one that may update or delete it.
	owner string
}

// Server is the fake. Build it with New and serve it with httptest.NewServer.
type Server struct {
	// token is the account New was given, which SetTeams changes; accounts holds the workspaces
	// every token the fake accepts can see, that one included.
	token    string
	accounts map[string][]string
	mux      *http.ServeMux

	mu       sync.Mutex
	next     int
	webhooks map[string]Webhook
	calls    []string // "METHOD path", in order
	refuse   map[string]int
	hook     func(call string)
}

// New returns a fake that accepts token and nothing else, and on which that token can see teams.
func New(token string, teams ...string) *Server {
	s := &Server{
		token:    token,
		accounts: map[string][]string{token: slices.Clone(teams)},
		webhooks: map[string]Webhook{},
		refuse:   map[string]int{},
		mux:      http.NewServeMux(),
	}
	s.mux.HandleFunc("GET /api/v2/team", s.listTeams)
	s.mux.HandleFunc("POST /api/v2/team/{team}/webhook", s.create)
	s.mux.HandleFunc("PUT /api/v2/webhook/{id}", s.update)
	s.mux.HandleFunc("DELETE /api/v2/webhook/{id}", s.remove)
	return s
}

// ServeHTTP answers one request: 401 without the token, the refusal a test set for this method and
// path if there is one, and otherwise what ClickUp would answer.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	key := r.Method + " " + r.URL.Path
	s.mu.Lock()
	s.calls = append(s.calls, key)
	status, refused := s.refuse[key]
	hook := s.hook
	s.mu.Unlock()
	if hook != nil {
		hook(key)
	}
	s.mu.Lock()
	_, known := s.accounts[r.Header.Get("Authorization")]
	s.mu.Unlock()
	if !known || len(r.Header.Values("Authorization")) != 1 {
		http.Error(w, `{"err":"Token invalid","ECODE":"OAUTH_025"}`, http.StatusUnauthorized)
		return
	}
	if refused {
		http.Error(w, `{"err":"refused by the test"}`, status)
		return
	}
	s.mux.ServeHTTP(w, r)
}

// Refuse makes every later request with this method and path answer status, until Allow.
func (s *Server) Refuse(method, path string, status int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.refuse[method+" "+path] = status
}

// OnRequest calls f with "METHOD path" at the start of every later request, before anything is
// answered: a test uses it to act at a chosen moment, such as cancelling the caller's context.
func (s *Server) OnRequest(f func(call string)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.hook = f
}

// Allow undoes Refuse.
func (s *Server) Allow(method, path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.refuse, method+" "+path)
}

// SetTeams replaces the workspaces the token New was given can see.
func (s *Server) SetTeams(teams ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.accounts[s.token] = slices.Clone(teams)
}

// AddAccount makes the fake accept token as well, seeing teams, the way a second tenant's token is
// another account at the same ClickUp. Adding a token again replaces its workspaces. An empty
// token is ignored: a request without an Authorization header is refused whatever is added.
func (s *Server) AddAccount(token string, teams ...string) {
	if token == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.accounts[token] = slices.Clone(teams)
}

// Forget deletes a webhook on ClickUp's side, the way a user deleting it in ClickUp would.
func (s *Server) Forget(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.webhooks, id)
}

// Webhooks returns every webhook the fake holds, ordered by id.
func (s *Server) Webhooks() []Webhook {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Webhook, 0, len(s.webhooks))
	for _, w := range s.webhooks {
		out = append(out, w)
	}
	slices.SortFunc(out, func(a, b Webhook) int {
		switch {
		case a.ID < b.ID:
			return -1
		case a.ID > b.ID:
			return 1
		}
		return 0
	})
	return out
}

// Calls returns every request the fake was sent, as "METHOD path", in order.
func (s *Server) Calls() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.calls)
}

// Count returns how many requests had this method and path prefix.
func (s *Server) Count(method, prefix string) int {
	n := 0
	for _, c := range s.Calls() {
		if strings.HasPrefix(c, method+" "+prefix) {
			n++
		}
	}
	return n
}

func (s *Server) listTeams(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	type team struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	out := struct {
		Teams []team `json:"teams"`
	}{Teams: []team{}}
	for _, t := range s.accounts[r.Header.Get("Authorization")] {
		out.Teams = append(out.Teams, team{ID: t, Name: "Workspace " + t})
	}
	s.mu.Unlock()
	writeJSON(w, out)
}

type webhookBody struct {
	Endpoint string   `json:"endpoint"`
	Events   []string `json:"events"`
	Status   string   `json:"status"`
}

func decodeBody(w http.ResponseWriter, r *http.Request) (webhookBody, bool) {
	var b webhookBody
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&b); err != nil || b.Endpoint == "" || len(b.Events) == 0 {
		http.Error(w, `{"err":"bad webhook body"}`, http.StatusBadRequest)
		return b, false
	}
	return b, true
}

func (s *Server) create(w http.ResponseWriter, r *http.Request) {
	team := r.PathValue("team")
	b, ok := decodeBody(w, r)
	if !ok {
		return
	}
	if b.Status != "" {
		http.Error(w, `{"err":"status is not a field of Create Webhook"}`, http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	token := r.Header.Get("Authorization")
	if !slices.Contains(s.accounts[token], team) {
		http.Error(w, `{"err":"Team not authorized","ECODE":"OAUTH_027"}`, http.StatusUnauthorized)
		return
	}
	for _, wh := range s.webhooks {
		if wh.Team == team && wh.Endpoint == b.Endpoint {
			http.Error(w, `{"err":"Webhook configuration already exists"}`, http.StatusBadRequest)
			return
		}
	}
	s.next++
	wh := Webhook{
		ID:       fmt.Sprintf("wh-%04d", s.next),
		Team:     team,
		Endpoint: b.Endpoint,
		Events:   b.Events,
		Secret:   newSecret(),
		owner:    token,
	}
	s.webhooks[wh.ID] = wh
	writeWebhook(w, wh)
}

func (s *Server) update(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	b, ok := decodeBody(w, r)
	if !ok {
		return
	}
	if b.Status == "" {
		http.Error(w, `{"err":"status is required"}`, http.StatusBadRequest)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	wh, found := s.webhooks[id]
	if !found || wh.owner != r.Header.Get("Authorization") {
		http.Error(w, `{"err":"Webhook not found"}`, http.StatusNotFound)
		return
	}
	wh.Endpoint, wh.Events = b.Endpoint, b.Events
	s.webhooks[id] = wh
	writeWebhook(w, wh)
}

func (s *Server) remove(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	s.mu.Lock()
	defer s.mu.Unlock()
	if wh, found := s.webhooks[id]; !found || wh.owner != r.Header.Get("Authorization") {
		http.Error(w, `{"err":"Webhook not found"}`, http.StatusNotFound)
		return
	}
	delete(s.webhooks, id)
	writeJSON(w, struct{}{})
}

func writeWebhook(w http.ResponseWriter, wh Webhook) {
	type body struct {
		ID       string   `json:"id"`
		TeamID   string   `json:"team_id"`
		Endpoint string   `json:"endpoint"`
		Events   []string `json:"events"`
		Secret   string   `json:"secret"` //nolint:gosec // G117: a fake's secret, made up per webhook
	}
	writeJSON(w, struct {
		ID      string `json:"id"`
		Webhook body   `json:"webhook"`
	}{ID: wh.ID, Webhook: body{ID: wh.ID, TeamID: wh.Team, Endpoint: wh.Endpoint, Events: wh.Events, Secret: wh.Secret}})
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func newSecret() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
