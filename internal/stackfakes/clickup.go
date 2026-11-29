package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"

	"github.com/gablooge/lawang/internal/provider/clickup/clickuptest"
)

// fakeClickUp is ClickUp's API as the compose stack serves it: the registration endpoints of
// clickuptest, and the two hydration endpoints of the acceptance suite's fakeClickUp, for the
// fixtures' one task.
//
// It refuses what ClickUp refuses, before anything else: a request without exactly one
// Authorization header carrying the token of an account it holds is a 401, whatever the path. A
// task other than the fixtures', and any path under /api/v2/task the provider does not call, is a
// 404, and the hydration endpoints take GET alone (405 otherwise).
//
// One place where it accepts what ClickUp would refuse: the fixtures' task is answered to every
// account it holds, whatever workspaces that account can see, where ClickUp refuses a token that
// cannot see the task's workspace. The M1 suite does not lean on it (each tenant's calls are counted
// under its own account, so a hydration made with another tenant's token is caught there), and the
// day B12's recordings land, a task per account is the way to close it.
type fakeClickUp struct {
	reg          *clickuptest.Server
	taskPath     string
	commentsPath string
	taskBody     []byte
	commentsBody []byte

	mu sync.Mutex
	// accounts maps a token to the name a test gave its account, and calls holds every request
	// made with that token, as "METHOD path", in order. A request with no token, or one no
	// account holds, is recorded under unattributed.
	accounts map[string]string
	calls    map[string][]string
}

// newFakeClickUp reads the fixtures from dir: the task and its comments, as the API answers them.
// The task id is read from the task fixture, so a recording that replaces it brings its own.
func newFakeClickUp(dir string) (*fakeClickUp, error) {
	task, err := os.ReadFile(filepath.Join(dir, "api_task.json")) //nolint:gosec // G304: the fixture directory the command was given
	if err != nil {
		return nil, fmt.Errorf("read the task fixture: %w", err)
	}
	comments, err := os.ReadFile(filepath.Join(dir, "api_comments.json")) //nolint:gosec // G304: as above
	if err != nil {
		return nil, fmt.Errorf("read the comments fixture: %w", err)
	}
	var t struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(task, &t); err != nil || t.ID == "" || strings.ContainsAny(t.ID, "/?#") {
		return nil, errors.New("the task fixture carries no usable id")
	}
	// clickuptest needs an account to start with. This one's token is random and handed to
	// nobody, so every account a request can use is one a test added.
	seed := make([]byte, 32)
	if _, err := rand.Read(seed); err != nil {
		return nil, err
	}
	return &fakeClickUp{
		reg:          clickuptest.New(hex.EncodeToString(seed)),
		taskPath:     "/api/v2/task/" + t.ID,
		commentsPath: "/api/v2/task/" + t.ID + "/comment",
		taskBody:     task,
		commentsBody: comments,
		accounts:     map[string]string{},
		calls:        map[string][]string{},
	}, nil
}

// unattributed is the name the calls no account made are counted under. No account can take it.
const unattributed = "_unattributed"

// unauthorized is ClickUp's answer to a token it does not know, as clickuptest writes it.
func unauthorized(w http.ResponseWriter) {
	http.Error(w, `{"err":"Token invalid","ECODE":"OAUTH_025"}`, http.StatusUnauthorized)
}

func (f *fakeClickUp) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	token := r.Header.Get("Authorization")
	f.mu.Lock()
	name, known := f.accounts[token]
	if !known {
		name = unattributed
	}
	f.calls[name] = append(f.calls[name], r.Method+" "+r.URL.Path)
	f.mu.Unlock()
	if !known || len(r.Header.Values("Authorization")) != 1 {
		unauthorized(w)
		return
	}

	switch path := r.URL.Path; {
	case path == f.taskPath || path == f.commentsPath:
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			http.Error(w, `{"err":"method not allowed"}`, http.StatusMethodNotAllowed)
			return
		}
		body := f.taskBody
		if path == f.commentsPath {
			body = f.commentsBody
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(body) //nolint:gosec // G705: a fixture file of this repository, served as JSON
	case path == "/api/v2/task" || strings.HasPrefix(path, "/api/v2/task/"):
		// Exact matches only, like fakeClickUp's switch: a provider that built
		// /task/{id}x or /task/{id}/comment/x must not be shown hydrating.
		http.Error(w, `{"err":"Task not found","ECODE":"ITEM_013"}`, http.StatusNotFound)
	default:
		f.reg.ServeHTTP(w, r)
	}
}

// account is the body of POST /accounts on the control port.
type account struct {
	Name  string   `json:"name"`
	Token string   `json:"token"` //nolint:gosec // G117: a fake account's token, made up by a test
	Teams []string `json:"teams"`
}

// webhook is one webhook as GET /webhooks on the control port lists it, secret included: it is
// what a test signs a delivery with, as ClickUp signs with it.
type webhook struct {
	ID       string `json:"id"`
	Team     string `json:"team"`
	Endpoint string `json:"endpoint"`
	Secret   string `json:"secret"` //nolint:gosec // G117: a fake's secret, made up per webhook
}

// control is the port a test sets the fake up and reads it back on:
//
//	POST /accounts                {"name":..., "token":..., "teams":[...]}: an account, 204
//	GET  /accounts/{name}/calls   {"calls":["METHOD path", ...]}: what its token was used for, and
//	                              under _unattributed what no account's token made
//	GET  /webhooks                {"webhooks":[...]}: every webhook held, with its secret
func (f *fakeClickUp) control() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /accounts", func(w http.ResponseWriter, r *http.Request) {
		var a account
		if err := decodeStrict(r, &a); err != nil || a.Name == "" || a.Name == unattributed || a.Token == "" || len(a.Teams) == 0 {
			http.Error(w, "an account needs a name, a token and at least one team", http.StatusBadRequest)
			return
		}
		f.mu.Lock()
		for tok, name := range f.accounts {
			if name == a.Name && tok != a.Token {
				f.mu.Unlock()
				http.Error(w, "that name is another token's", http.StatusConflict)
				return
			}
		}
		f.accounts[a.Token] = a.Name
		f.mu.Unlock()
		f.reg.AddAccount(a.Token, a.Teams...)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /accounts/{name}/calls", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		calls := slices.Clone(f.calls[r.PathValue("name")])
		f.mu.Unlock()
		if calls == nil {
			calls = []string{}
		}
		writeJSON(w, map[string][]string{"calls": calls})
	})
	mux.HandleFunc("GET /webhooks", func(w http.ResponseWriter, _ *http.Request) {
		out := []webhook{}
		for _, h := range f.reg.Webhooks() {
			out = append(out, webhook{ID: h.ID, Team: h.Team, Endpoint: h.Endpoint, Secret: h.Secret})
		}
		writeJSON(w, map[string][]webhook{"webhooks": out})
	})
	return mux
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

// decodeStrict reads one JSON object with no unknown field into v.
func decodeStrict(r *http.Request, v any) error {
	b, err := readAllLimited(r.Body, readJSONLimit)
	if err != nil {
		return err
	}
	dec := json.NewDecoder(strings.NewReader(string(b)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("more than one JSON value")
	}
	return nil
}
