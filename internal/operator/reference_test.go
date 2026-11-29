package operator_test

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gablooge/lawang/internal/operator"
	"github.com/gablooge/lawang/internal/provider"
	"github.com/gablooge/lawang/internal/provider/clickup"
	"github.com/gablooge/lawang/internal/provider/clickup/clickuptest"
)

// The reference, docs/api/README.md, is a walkthrough: each step is a sh block with one curl
// command, followed by the line "<!-- response: METHOD /v1/template STATUS -->" and a json block
// with the body the API answers. The tests below parse the steps, hold each example to the spec,
// and then run the steps themselves against the API, serving the real ClickUp provider against
// its fake, and compare every answer with the example the reference shows.

const readmeFile = "../../docs/api/README.md"

// The values the walkthrough's environment variables stand for when it is run here. The tenant
// and the workspace are the ones the reference shows, so its bodies are this test's bodies.
const (
	referenceTenant    = "acme"
	referenceWorkspace = "9012345"
	referenceToken     = "lawang-test-clickup-token-7c2e"
)

var referenceEnv = map[string]string{
	"CLICKUP_TOKEN":     referenceToken,
	"WRONG_TOKEN":       "lawang-test-a-token-clickup-refuses",
	"LAWANG_SINK_TOKEN": "lawang-test-sink-token-4e1b",
}

// readmeStep is one step of the reference: the request its curl command sends and the answer it
// shows.
type readmeStep struct {
	line           int    // the response marker's line
	method, target string // what the curl command sends
	auth           bool   // whether it sends the operator credential (the header file)
	body           []byte // the request body, the environment substituted; nil for none
	annotated      string // the operation the marker names
	status         int
	response       []byte
}

var (
	responseMarker = regexp.MustCompile(`^<!-- response: ([A-Z]+) (/\S*) (\d{3}) -->$`)
	curlURL        = regexp.MustCompile(`"\$LAWANG_API_URL(/[^"]*)"`)
	curlMethod     = regexp.MustCompile(`(?:^|\s)-X\s+([A-Z]+)(?:\s|$)`)
	curlData       = regexp.MustCompile(`(?:^|\s)--data\s+'([^']*)'`)
	printfPipe     = regexp.MustCompile(`^printf '([^']*)' "\$([A-Z_]+)" \| curl `)
)

// curlStep reads the request out of one logical curl command line.
func curlStep(cmd string) (readmeStep, error) {
	var s readmeStep
	u := curlURL.FindStringSubmatch(cmd)
	if u == nil {
		return s, fmt.Errorf("the curl command names no \"$LAWANG_API_URL/...\": %s", cmd)
	}
	s.target = u[1]
	s.auth = strings.Contains(cmd, `-H @"$LAWANG_AUTH"`)
	switch {
	case curlData.MatchString(cmd):
		s.body = []byte(curlData.FindStringSubmatch(cmd)[1])
	case strings.Contains(cmd, "--data-binary @-"):
		m := printfPipe.FindStringSubmatch(cmd)
		if m == nil || strings.Count(m[1], "%s") != 1 {
			return s, fmt.Errorf("a body on stdin comes from printf '<one %%s>' \"$VAR\" | curl: %s", cmd)
		}
		v, ok := referenceEnv[m[2]]
		if !ok {
			return s, fmt.Errorf("$%s has no value in referenceEnv", m[2])
		}
		s.body = []byte(strings.Replace(m[1], "%s", v, 1))
	case strings.Contains(cmd, " -d") || strings.Contains(cmd, "--data"):
		return s, fmt.Errorf("a body is given as --data '<json>' or piped to --data-binary @-: %s", cmd)
	}
	s.method = http.MethodGet
	if s.body != nil {
		s.method = http.MethodPost
	}
	if m := curlMethod.FindStringSubmatch(cmd); m != nil {
		s.method = m[1]
	}
	return s, nil
}

// readmeSteps parses every step of the reference, in order. A sh block with a curl command in it
// must be followed by a response marker and a json block before anything else that is fenced, and
// a marker must follow a curl command.
func readmeSteps(t *testing.T) []readmeStep {
	t.Helper()
	f, err := os.Open(readmeFile)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	var (
		steps   []readmeStep
		pending *readmeStep // a curl command whose marker has not been read yet
		marked  *readmeStep // a marker whose json block has not been read yet
		fence   string      // the language of the open block, "" outside one
		logical string      // a sh line being continued
		n       int
	)
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		n++
		line := sc.Text()
		switch {
		case fence == "" && strings.HasPrefix(line, "```"):
			fence = strings.TrimPrefix(line, "```")
			if fence == "" {
				fence = "text"
			}
			if marked != nil && fence != "json" {
				t.Fatalf("README.md:%d: a response marker is followed by a %s block, not json", marked.line, fence)
			}
			if marked == nil && pending != nil {
				t.Fatalf("README.md:%d: a curl command with no response marker after it", n)
			}
		case fence != "" && line == "```":
			if fence == "json" && marked != nil {
				steps = append(steps, *marked)
				marked = nil
			}
			fence = ""
		case fence == "json" && marked != nil:
			marked.response = append(append(marked.response, line...), '\n')
		case fence == "sh":
			// A command continues over lines ending in a backslash or a pipe.
			logical += " " + strings.TrimSpace(strings.TrimSuffix(line, `\`))
			if strings.HasSuffix(line, `\`) || strings.HasSuffix(line, "|") {
				continue
			}
			cmd := strings.TrimSpace(logical)
			logical = ""
			if !strings.Contains(cmd, "curl ") || strings.HasPrefix(cmd, "#") {
				continue
			}
			if pending != nil {
				t.Fatalf("README.md:%d: two curl commands in one step", n)
			}
			s, err := curlStep(cmd)
			if err != nil {
				t.Fatalf("README.md:%d: %v", n, err)
			}
			pending = &s
		case fence == "":
			m := responseMarker.FindStringSubmatch(line)
			if m == nil {
				continue
			}
			if pending == nil {
				t.Fatalf("README.md:%d: a response marker with no curl command before it", n)
			}
			pending.line = n
			pending.annotated = m[1] + " " + m[2]
			pending.status, _ = strconv.Atoi(m[3])
			marked, pending = pending, nil
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	if pending != nil || marked != nil {
		t.Fatal("README.md ends inside a step")
	}
	return steps
}

// TestTheReferenceExamplesAreWhatTheSpecSays holds every step of the reference to the spec: the
// curl command reaches the operation its marker names, it sends the operator credential unless the
// step shows the 401, the status is one the spec lists, the body is valid against the schema for
// that status, a request that succeeds sends a body the spec takes, and every operation of the
// spec has a step.
func TestTheReferenceExamplesAreWhatTheSpecSays(t *testing.T) {
	t.Parallel()
	s := spec(t)
	shown := map[string]bool{}
	for _, st := range readmeSteps(t) {
		op := s.operation(st.method, st.target)
		if op == nil {
			t.Errorf("README.md:%d: %s %s reaches no operation of the spec", st.line, st.method, st.target)
			continue
		}
		if op.pattern != st.annotated {
			t.Errorf("README.md:%d: the curl command reaches %s, and the marker says %s", st.line, op.pattern, st.annotated)
			continue
		}
		shown[op.pattern] = true
		if st.auth != (st.status != http.StatusUnauthorized) {
			t.Errorf("README.md:%d: a step that shows %d %s the operator credential", st.line, st.status,
				map[bool]string{true: "sends", false: "does not send"}[st.auth])
		}
		resp, ok := op.responses[st.status]
		if !ok {
			t.Errorf("README.md:%d: %s does not answer %d", st.line, op.pattern, st.status)
			continue
		}
		if err := validateJSON(resp.schema, st.response); err != nil {
			t.Errorf("README.md:%d: the %s %d example is refused by the spec: %v", st.line, op.pattern, st.status, err)
		}
		if st.status < 300 && op.request != nil {
			if err := validateJSON(op.request, st.body); err != nil {
				t.Errorf("README.md:%d: the request body is refused by the spec: %v", st.line, err)
			}
		}
		if err := encodableTimes(st.response); err != nil {
			t.Errorf("README.md:%d: %v", st.line, err)
		}
	}
	for pattern := range s.ops {
		if !shown[pattern] {
			t.Errorf("README.md shows no step for %s", pattern)
		}
	}
}

// TestTheReferenceWalkthroughIsWhatTheAPIAnswers runs every step of the reference, in order,
// against the API serving the real ClickUp provider against its fake, as the tenant the reference
// shows. Each answer must have the status the step shows and the body it shows, after
// normalizing only what differs from one run to the next: the timestamps, the ids Lawang mints and
// the webhook ids ClickUp issues.
func TestTheReferenceWalkthroughIsWhatTheAPIAnswers(t *testing.T) {
	t.Parallel()
	e := openEnv(t)
	srv := httptest.NewServer(clickuptest.New(referenceToken, referenceWorkspace))
	t.Cleanup(srv.Close)
	cu, err := clickup.New(clickup.Options{
		Tokens: clickup.VaultTokens(e.v), BaseURL: srv.URL,
		WebhookEndpoint: "https://lawang.example.test/ingress/" + clickup.Key,
	})
	if err != nil {
		t.Fatal(err)
	}
	if e.pr, err = provider.NewRegistry(cu); err != nil {
		t.Fatal(err)
	}
	e.handler = e.handlerWith(e.v)
	tok, err := operator.IssueCredential(e.ctx, e.db, referenceTenant)
	if err != nil {
		t.Fatal(err)
	}

	steps := readmeSteps(t)
	if len(steps) == 0 {
		t.Fatal("README.md has no steps")
	}
	for _, st := range steps {
		token := ""
		if st.auth {
			token = tok
		}
		var body any
		if st.body != nil {
			body = string(st.body)
		}
		r := e.do(token, st.method, st.target, body)
		if r.status != st.status {
			t.Errorf("README.md:%d: %s %s answered %d, and the reference shows %d: %s",
				st.line, st.method, st.target, r.status, st.status, r.body)
			continue
		}
		got, err := normalized(r.body)
		if err != nil {
			t.Fatalf("README.md:%d: the API's answer: %v", st.line, err)
		}
		want, err := normalized(st.response)
		if err != nil {
			t.Fatalf("README.md:%d: the reference's example: %v", st.line, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("README.md:%d: %s %s answered\n  %s\nand the reference shows\n  %s",
				st.line, st.method, st.target, bytes.TrimSpace(r.body), bytes.TrimSpace(st.response))
		}
	}
}

// The values normalized compares by shape and not by value, because they differ on every run.
var (
	ulidPattern = regexp.MustCompile(`^[0-9A-HJKMNP-TV-Z]{26}$`)
	timeKeys    = map[string]bool{"created_at": true, "updated_at": true}
)

// normalized decodes a body and replaces the timestamps, Lawang's subscription ids and the
// provider's webhook ids with placeholders, after checking each is the kind of value it stands for.
func normalized(body []byte) (any, error) {
	var v any
	if err := json.Unmarshal(body, &v); err != nil {
		return nil, fmt.Errorf("not JSON: %w", err)
	}
	var walk func(v any) (any, error)
	walk = func(v any) (any, error) {
		switch v := v.(type) {
		case map[string]any:
			for k, e := range v {
				s, isString := e.(string)
				switch {
				case timeKeys[k] && isString:
					if _, err := time.Parse(time.RFC3339Nano, s); err != nil {
						return nil, fmt.Errorf("%s is not a timestamp: %q", k, s)
					}
					v[k] = "<time>"
				case k == "id" && isString:
					if !ulidPattern.MatchString(s) {
						return nil, fmt.Errorf("id is not a ULID: %q", s)
					}
					v[k] = "<id>"
				case k == "external" && isString && s != "":
					v[k] = "<external>"
				default:
					n, err := walk(e)
					if err != nil {
						return nil, err
					}
					v[k] = n
				}
			}
		case []any:
			for i, e := range v {
				n, err := walk(e)
				if err != nil {
					return nil, err
				}
				v[i] = n
			}
		}
		return v, nil
	}
	return walk(v)
}

// encodableTimes refuses a timestamp in an example that encoding/json could not have written,
// such as one with trailing zeros in its fraction: the example would show a spelling no answer has.
func encodableTimes(body []byte) error {
	var v any
	if err := json.Unmarshal(body, &v); err != nil {
		return err
	}
	var walk func(v any) error
	walk = func(v any) error {
		switch v := v.(type) {
		case map[string]any:
			for k, e := range v {
				if s, ok := e.(string); ok && timeKeys[k] {
					ts, err := time.Parse(time.RFC3339Nano, s)
					if err != nil {
						return fmt.Errorf("%s is not a timestamp: %q", k, s)
					}
					out, _ := json.Marshal(ts)
					if string(out) != strconv.Quote(s) {
						return fmt.Errorf("%s is %q, which encoding/json writes as %s", k, s, out)
					}
				}
				if err := walk(e); err != nil {
					return err
				}
			}
		case []any:
			for _, e := range v {
				if err := walk(e); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return walk(v)
}
