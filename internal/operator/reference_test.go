package operator_test

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"reflect"
	"regexp"
	"slices"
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

// referenceEnv are the variables a step may pipe into curl on stdin, through printf, and the value
// each stands for here. A step naming any other is refused. LAWANG_SINK_TOKEN is the sink's bearer
// token, for the /v1/sink steps.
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
	// curlURL is the one URL word: a path under the API, and no query, which no step needs.
	curlURL    = regexp.MustCompile(`^"\$LAWANG_API_URL(/[^"$?#` + "`" + `\\]*)"$`)
	curlData   = regexp.MustCompile(`^'([^']*)'$`)
	curlMethod = regexp.MustCompile(`^(GET|POST|DELETE|PUT|PATCH)$`)
	printfPipe = regexp.MustCompile(`^printf '([^'$]*)' "\$([A-Z_]+)" \| (curl .*)$`)
	// shellVar is a parameter expansion, in any of its spellings.
	shellVar = regexp.MustCompile(`\$\{?([A-Za-z_][A-Za-z0-9_]*)?`)
)

// The only variables a curl command of the reference may name. The operator token reaches curl
// only through the header file, and the provider credential only on stdin: a token named on a
// curl command line is in its argv, which every process on the machine can read.
var curlVars = map[string]bool{"LAWANG_API_URL": true, "LAWANG_AUTH": true}

// curlWords splits a command into words the way the shell does for the quoting the reference
// uses: single and double quotes, kept in the word, and no escapes.
func curlWords(cmd string) ([]string, error) {
	var (
		words []string
		cur   strings.Builder
		quote rune
		in    bool
	)
	for _, r := range cmd {
		switch {
		case quote != 0:
			cur.WriteRune(r)
			if r == quote {
				quote = 0
			}
		case r == '\'' || r == '"':
			quote, in = r, true
			cur.WriteRune(r)
		case r == ' ':
			if in {
				words = append(words, cur.String())
				cur.Reset()
				in = false
			}
		default:
			cur.WriteRune(r)
			in = true
		}
	}
	if quote != 0 {
		return nil, errors.New("an unclosed quote")
	}
	if in {
		words = append(words, cur.String())
	}
	return words, nil
}

// httpClients are the commands, other than curl, that could send a request from a setup line,
// where nothing would hold them to the rules a step is held to.
var httpClients = map[string]bool{
	"wget": true, "http": true, "https": true, "xh": true, "httpie": true,
	"nc": true, "ncat": true, "socat": true, "telnet": true,
}

// commandWrappers run the command that follows them, so the program is the word after.
var commandWrappers = map[string]bool{
	"sudo": true, "env": true, "command": true, "exec": true, "time": true, "nohup": true,
	"xargs": true, "builtin": true, "doas": true,
}

// shellCommands splits a sh line into the commands it runs: at an unquoted ; | & ( ) or newline,
// and at a $( or a backtick even inside double quotes, which run a command there too. Text inside
// single quotes is literal and never starts one. A substitution's command is returned on its own,
// and the command around it goes on, with the word "<subst>" where the substitution was.
func shellCommands(line string) []string {
	type frame struct {
		cur      strings.Builder
		quote    rune // the quote open in this frame
		backtick bool // the frame is a backtick substitution, closed by the next backtick
	}
	var out []string
	stack := []*frame{{}}
	top := func() *frame { return stack[len(stack)-1] }
	flush := func(f *frame) {
		if s := strings.TrimSpace(f.cur.String()); s != "" {
			out = append(out, s)
		}
		f.cur.Reset()
	}
	open := func(backtick bool) { stack = append(stack, &frame{backtick: backtick}) }
	closeSub := func() {
		f := top()
		flush(f)
		stack = stack[:len(stack)-1]
		top().cur.WriteString("<subst>")
	}
	rs := []rune(line)
	for i := 0; i < len(rs); i++ {
		r, f := rs[i], top()
		switch {
		case f.quote == '\'':
			if r == '\'' {
				f.quote = 0
			}
			f.cur.WriteRune(r)
		case r == '`' && f.backtick && len(stack) > 1:
			closeSub()
		case r == '`':
			open(true)
		case r == '$' && i+1 < len(rs) && rs[i+1] == '(':
			open(false)
			i++
		case r == ')' && f.quote == 0 && !f.backtick && len(stack) > 1:
			closeSub()
		case f.quote == '"':
			if r == '"' {
				f.quote = 0
			}
			f.cur.WriteRune(r)
		case r == '\'' || r == '"':
			f.quote = r
			f.cur.WriteRune(r)
		case strings.ContainsRune(";|&()\n", r):
			flush(f)
		default:
			f.cur.WriteRune(r)
		}
	}
	for len(stack) > 1 {
		closeSub()
	}
	flush(top())
	return out
}

// programOf returns the word in a command's program position, after any NAME=value assignments
// and wrappers such as sudo or env, or "" for a command that is only assignments.
func programOf(command string) string {
	for _, w := range strings.FieldsFunc(command, func(r rune) bool { return r == ' ' || r == '\t' }) {
		if i := strings.IndexByte(w, '='); i > 0 && !strings.ContainsAny(w[:i], `'"$`) {
			continue // an assignment
		}
		if commandWrappers[w] {
			continue
		}
		return w
	}
	return ""
}

// operatorTokenSetup is the one setup line that may name the operator token: it writes the header
// file, with printf, a builtin, so the token is in no process list.
var operatorTokenSetup = regexp.MustCompile(`^printf '[^']*' "\$LAWANG_OPERATOR_TOKEN" > "\$LAWANG_AUTH"$`)

// classifyLine decides what one logical sh line of the reference is: a step (it runs curl, and
// curlStep must then take it), or a setup line, which sends no request. It refuses a line that runs
// an HTTP client other than curl, reaches the network through bash's /dev/tcp, runs a program named
// by a variable or a quoted word (which could be curl spelled so that nothing reads it as a step),
// or names the operator token anywhere but the line that writes the header file.
func classifyLine(line string) (step bool, err error) {
	if strings.Contains(line, "/dev/tcp/") || strings.Contains(line, "/dev/udp/") {
		return false, fmt.Errorf("the line opens a socket through /dev/tcp or /dev/udp: %s", line)
	}
	for _, c := range shellCommands(line) {
		p := programOf(c)
		switch {
		case p == "":
		case strings.ContainsAny(p, "$`"):
			return false, fmt.Errorf("the program %s is named by a variable, so no reader can tell what runs: %s", p, line)
		case strings.ContainsAny(p, `'"\`):
			return false, fmt.Errorf("the program %s is quoted, which hides what runs: %s", p, line)
		case path.Base(p) == "curl":
			step = true
		case httpClients[path.Base(p)]:
			return false, fmt.Errorf("%s is run here, and the reference makes its requests with curl only, "+
				"which this test reads: %s", path.Base(p), line)
		}
	}
	if !step && strings.Contains(line, "$LAWANG_OPERATOR_TOKEN") && !operatorTokenSetup.MatchString(line) {
		return false, fmt.Errorf("the operator token is named here, and only the printf that writes "+
			"\"$LAWANG_AUTH\" may name it: %s", line)
	}
	return step, nil
}

// curlStep reads the request out of one logical curl command line. It refuses every curl option
// the reference has no use for and every variable but the two curlVars names, so that the rule the
// reference opens with (no token on a command line) is a test and not a convention, and so that a
// command cannot send something the walkthrough does not.
func curlStep(cmd string) (readmeStep, error) {
	var s readmeStep
	// A backtick is a command substitution even inside double quotes, and its output lands in
	// curl's argv; a backslash is an escape the word splitter below does not model. Neither is in
	// any step, so both are refused anywhere in one.
	if strings.ContainsAny(cmd, "`\\") {
		return s, fmt.Errorf("a step has no backtick and no backslash: %s", cmd)
	}
	stdin := ""
	if m := printfPipe.FindStringSubmatch(cmd); m != nil {
		if strings.Count(m[1], "%s") != 1 {
			return s, fmt.Errorf("a body on stdin is printf '<one %%s>' \"$VAR\" | curl: %s", cmd)
		}
		v, ok := referenceEnv[m[2]]
		if !ok {
			return s, fmt.Errorf("$%s has no value in referenceEnv", m[2])
		}
		stdin, cmd = strings.Replace(m[1], "%s", v, 1), m[3]
	} else if !strings.HasPrefix(cmd, "curl ") {
		return s, fmt.Errorf("a step is curl, or printf piped to curl: %s", cmd)
	}
	// One command: no second one after it, no redirection, no background job, no further pipe.
	if strings.ContainsAny(cmd, ";&|<>") {
		return s, fmt.Errorf("a step is one curl command, with no ; & | < or > in it: %s", cmd)
	}
	for _, m := range shellVar.FindAllStringSubmatch(cmd, -1) {
		if !curlVars[m[1]] || strings.HasPrefix(m[0], "${") {
			return s, fmt.Errorf("the curl command names %s: only $LAWANG_API_URL and $LAWANG_AUTH may appear in one, "+
				"so that no token is ever in curl's argv: %s", m[0], cmd)
		}
	}
	words, err := curlWords(cmd)
	if err != nil {
		return s, fmt.Errorf("%w: %s", err, cmd)
	}
	s.method = ""
	for i := 1; i < len(words); i++ {
		w, next := words[i], ""
		if i+1 < len(words) {
			next = words[i+1]
		}
		switch {
		case w == "-sS":
		case w == "-H" && next == `@"$LAWANG_AUTH"`:
			s.auth = true
			i++
		case w == "-H" && next == `'Content-Type: application/json'`:
			i++
		case w == "-X" && curlMethod.MatchString(next):
			s.method = next
			i++
		case w == "--data" && strings.HasPrefix(next, "'@"):
			// curl reads --data @file as the file's contents, which is not what this test would send.
			return s, fmt.Errorf("a --data body is written out, never read from a file with @: %s", cmd)
		case w == "--data" && curlData.MatchString(next) && s.body == nil:
			s.body = []byte(curlData.FindStringSubmatch(next)[1])
			i++
		case w == "--data-binary" && next == "@-" && stdin != "" && s.body == nil:
			s.body = []byte(stdin)
			i++
		case curlURL.MatchString(w) && s.target == "":
			s.target = curlURL.FindStringSubmatch(w)[1]
		default:
			return s, fmt.Errorf("the curl word %q is not one the reference uses (-sS, -H @\"$LAWANG_AUTH\", "+
				"-H 'Content-Type: application/json', -X <METHOD>, --data '<json>', --data-binary @- after printf, "+
				"and one \"$LAWANG_API_URL/...\"): %s", w, cmd)
		}
	}
	if s.target == "" {
		return s, fmt.Errorf("the curl command names no \"$LAWANG_API_URL/...\": %s", cmd)
	}
	if stdin != "" && s.body == nil {
		return s, fmt.Errorf("printf pipes a body to a curl command that does not read it: %s", cmd)
	}
	if s.method == "" {
		s.method = http.MethodGet
		if s.body != nil {
			s.method = http.MethodPost
		}
	}
	return s, nil
}

// readmeSteps parses the reference, docs/api/README.md, failing the test on anything
// parseReference refuses.
func readmeSteps(t *testing.T) []readmeStep {
	t.Helper()
	f, err := os.Open(readmeFile)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	steps, err := parseReference(f)
	if err != nil {
		t.Fatalf("README.md:%v", err)
	}
	return steps
}

// parseReference reads every step of a reference, in order. A sh block with a curl command in it
// must be followed by a response marker and a json block before anything else that is fenced, and
// a marker must follow a curl command. Every other sh line goes through classifyLine. An error
// starts with the line number it is about.
func parseReference(r io.Reader) ([]readmeStep, error) {
	var (
		steps   []readmeStep
		pending *readmeStep // a curl command whose marker has not been read yet
		marked  *readmeStep // a marker whose json block has not been read yet
		fence   string      // the language of the open block, "" outside one
		logical string      // a sh line being continued
		n       int
	)
	sc := bufio.NewScanner(r)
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
				return nil, fmt.Errorf("%d: a response marker is followed by a %s block, not json", marked.line, fence)
			}
			if marked == nil && pending != nil {
				return nil, fmt.Errorf("%d: a curl command with no response marker after it", n)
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
			if strings.HasPrefix(cmd, "#") {
				continue
			}
			step, err := classifyLine(cmd)
			if err != nil {
				return nil, fmt.Errorf("%d: %w", n, err)
			}
			if !step {
				continue
			}
			if pending != nil {
				return nil, fmt.Errorf("%d: two curl commands in one step", n)
			}
			s, err := curlStep(cmd)
			if err != nil {
				return nil, fmt.Errorf("%d: %w", n, err)
			}
			pending = &s
		case fence == "":
			m := responseMarker.FindStringSubmatch(line)
			if m == nil {
				continue
			}
			if pending == nil {
				return nil, fmt.Errorf("%d: a response marker with no curl command before it", n)
			}
			pending.line = n
			pending.annotated = m[1] + " " + m[2]
			pending.status, _ = strconv.Atoi(m[3])
			marked, pending = pending, nil
		}
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if pending != nil || marked != nil {
		return nil, fmt.Errorf("%d: the reference ends inside a step", n)
	}
	return steps, nil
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
	answers, examples := newNormalizer(false), newNormalizer(true)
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
		got, err := answers.normalize(r.body)
		if err != nil {
			t.Fatalf("README.md:%d: the API's answer: %v", st.line, err)
		}
		want, err := examples.normalize(st.response)
		if err != nil {
			t.Fatalf("README.md:%d: the reference's example: %v", st.line, err)
		}
		if !reflect.DeepEqual(got, want) {
			gotJSON, _ := json.Marshal(got)
			wantJSON, _ := json.Marshal(want)
			t.Errorf("README.md:%d: %s %s answered\n  %s\nand the reference shows\n  %s\nnormalized, the answer is\n  %s\nand the example\n  %s",
				st.line, st.method, st.target, bytes.TrimSpace(r.body), bytes.TrimSpace(st.response), gotJSON, wantJSON)
		}
	}
	if err := sameOrder(answers, examples); err != nil {
		t.Errorf("README.md: %v", err)
	}
}

// The values a normalizer compares by where they first appeared, because they differ on every run.
var (
	ulidPattern = regexp.MustCompile(`^[0-9A-HJKMNP-TV-Z]{26}$`)
	uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	timeKeys    = map[string]bool{"created_at": true, "updated_at": true}
)

// normalizer replaces the timestamps, Lawang's subscription ids and the provider's webhook ids
// with placeholders numbered by first appearance across a whole walkthrough: the n-th distinct
// timestamp is "<time#n>" wherever it appears again. One normalizer reads the API's answers and
// another the reference's examples, so the same value in the API's answers must be the same value
// in the reference, and two different ones two different ones. That holds the reference's own
// claims ("comes back unchanged", "keep their ids") without injecting a clock or an id source.
type normalizer struct {
	reference bool // the examples: an external id must look like the UUID ClickUp issues
	seen      map[string]map[string]int
	instants  []time.Time // the timestamps by placeholder number, from 1
}

// createdNotAfterUpdated refuses an object whose updated_at is before its created_at, which no
// row the API reads can have.
func createdNotAfterUpdated(v map[string]any) error {
	c, okc := v["created_at"].(string)
	u, oku := v["updated_at"].(string)
	if !okc || !oku {
		return nil
	}
	ct, err := time.Parse(time.RFC3339Nano, c)
	if err != nil {
		return fmt.Errorf("created_at is not a timestamp: %q", c)
	}
	ut, err := time.Parse(time.RFC3339Nano, u)
	if err != nil {
		return fmt.Errorf("updated_at is not a timestamp: %q", u)
	}
	if ut.Before(ct) {
		return fmt.Errorf("updated_at %s is before created_at %s", u, c)
	}
	return nil
}

// sameOrder reports where two normalizers that numbered the same placeholders disagree about which
// of two timestamps came first. Equal placeholders already pin which instants are equal; this pins
// their order, so the reference cannot show an instant before one the API answered after it.
func sameOrder(answers, examples *normalizer) error {
	if len(answers.instants) != len(examples.instants) {
		return fmt.Errorf("the API answered %d distinct timestamps, and the reference shows %d",
			len(answers.instants), len(examples.instants))
	}
	for i := range answers.instants {
		for j := i + 1; j < len(answers.instants); j++ {
			if a, e := answers.instants[i].Compare(answers.instants[j]), examples.instants[i].Compare(examples.instants[j]); a != e {
				return fmt.Errorf("timestamps <time#%d> and <time#%d> are in one order in the API's answers (%d) "+
					"and in another in the reference (%s, %s)", i+1, j+1, a,
					examples.instants[i].Format(time.RFC3339Nano), examples.instants[j].Format(time.RFC3339Nano))
			}
		}
	}
	return nil
}

func newNormalizer(reference bool) *normalizer {
	return &normalizer{reference: reference, seen: map[string]map[string]int{}}
}

func (n *normalizer) placeholder(kind, value string) string {
	m := n.seen[kind]
	if m == nil {
		m = map[string]int{}
		n.seen[kind] = m
	}
	i, ok := m[value]
	if !ok {
		i = len(m) + 1
		m[value] = i
	}
	return fmt.Sprintf("<%s#%d>", kind, i)
}

// normalize decodes a body and replaces the values above, after checking each is the kind of value
// it stands for. Keys are walked in order, so the numbering does not depend on map iteration.
func (n *normalizer) normalize(body []byte) (any, error) {
	var v any
	if err := json.Unmarshal(body, &v); err != nil {
		return nil, fmt.Errorf("not JSON: %w", err)
	}
	var walk func(v any) (any, error)
	walk = func(v any) (any, error) {
		switch v := v.(type) {
		case map[string]any:
			if err := createdNotAfterUpdated(v); err != nil {
				return nil, err
			}
			for _, k := range slices.Sorted(maps.Keys(v)) {
				s, isString := v[k].(string)
				switch {
				case timeKeys[k] && isString:
					ts, err := time.Parse(time.RFC3339Nano, s)
					if err != nil {
						return nil, fmt.Errorf("%s is not a timestamp: %q", k, s)
					}
					// By the instant, so that two spellings of one instant are one value.
					key := strconv.FormatInt(ts.UnixNano(), 10)
					if _, ok := n.seen["time"][key]; !ok {
						n.instants = append(n.instants, ts)
					}
					v[k] = n.placeholder("time", key)
				case k == "id" && isString:
					if !ulidPattern.MatchString(s) {
						return nil, fmt.Errorf("id is not a ULID: %q", s)
					}
					v[k] = n.placeholder("id", s)
				case k == "external" && isString:
					if n.reference && !uuidPattern.MatchString(s) {
						return nil, fmt.Errorf("external is %q, and a ClickUp webhook id is a UUID", s)
					}
					v[k] = n.placeholder("external", s)
				default:
					e, err := walk(v[k])
					if err != nil {
						return nil, err
					}
					v[k] = e
				}
			}
		case []any:
			for i, e := range v {
				e, err := walk(e)
				if err != nil {
					return nil, err
				}
				v[i] = e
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
