package operator_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"go.yaml.in/yaml/v3"

	"github.com/gablooge/lawang/internal/operator"
	"github.com/gablooge/lawang/internal/provider"
	"github.com/gablooge/lawang/internal/provider/fake"
	"github.com/gablooge/lawang/internal/store"
	"github.com/gablooge/lawang/internal/vault"
)

// The spec this file holds to the code (docs/api, issue #81). The reference is reference_test.go's.
const (
	specFile = "../../docs/api/openapi.yaml"
	// specURL is the name the spec is given inside the schema compiler. It resolves nowhere: the
	// compiler is handed the document and loads nothing from the network.
	specURL = "https://lawang.invalid/docs/api/openapi.json"
)

// The OpenAPI 3.1 meta-schemas in testdata/oas31, by the URL each is published at.
var metaSchemas = map[string]string{
	"https://spec.openapis.org/oas/3.1/schema/2022-10-07":      "testdata/oas31/schema.json",
	"https://spec.openapis.org/oas/3.1/schema-base/2022-10-07": "testdata/oas31/schema-base.json",
	"https://spec.openapis.org/oas/3.1/dialect/base":           "testdata/oas31/dialect-base.json",
	"https://spec.openapis.org/oas/3.1/meta/base":              "testdata/oas31/meta-base.json",
}

// specMethods are the operation keys of an OpenAPI path item.
var specMethods = []string{"get", "put", "post", "delete", "options", "head", "patch", "trace"}

// apiSpec is docs/api/openapi.yaml, read once and compiled.
type apiSpec struct {
	doc any // the document as JSON values, the way the schema compiler takes it
	ops map[string]*specOp
	// mux holds one pattern per operation, spelled the way an ingress.Route spells it, so that a
	// request can be matched to its operation by net/http's own rules.
	mux      *http.ServeMux
	errorSch *jsonschema.Schema
}

type specOp struct {
	pattern   string // "GET /v1/connections/{provider}"
	request   *jsonschema.Schema
	responses map[int]specResponse
}

type specResponse struct {
	schema  *jsonschema.Schema
	headers []string // the headers the spec says are always there
}

var loadSpec = sync.OnceValues(func() (*apiSpec, error) {
	raw, err := os.ReadFile(specFile)
	if err != nil {
		return nil, err
	}
	doc, err := yamlToJSON(raw)
	if err != nil {
		return nil, err
	}
	return compileSpec(doc)
})

func spec(t testing.TB) *apiSpec {
	t.Helper()
	s, err := loadSpec()
	if err != nil {
		t.Fatalf("docs/api/openapi.yaml: %v", err)
	}
	return s
}

// yamlToJSON decodes YAML into the JSON values the schema compiler takes. It goes through
// encoding/json rather than handing the decoder's values over, because YAML has keys and scalars
// JSON does not (an unquoted 200 is an integer key, an unquoted date a timestamp), and a document
// that only means what it says as YAML is not one every OpenAPI tool reads the same way.
func yamlToJSON(raw []byte) (any, error) {
	var v any
	if err := yaml.Unmarshal(raw, &v); err != nil {
		return nil, err
	}
	if err := jsonKeys(v, ""); err != nil {
		return nil, err
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return jsonschema.UnmarshalJSON(bytes.NewReader(b))
}

// jsonKeys refuses a mapping key that is not a string, naming where it is.
func jsonKeys(v any, at string) error {
	switch v := v.(type) {
	case map[string]any:
		for k, e := range v {
			if err := jsonKeys(e, at+"/"+k); err != nil {
				return err
			}
		}
	case map[any]any:
		// The decoder builds this kind of map when any key of the mapping is not a string.
		for k := range v {
			if _, ok := k.(string); !ok {
				return fmt.Errorf("%s: the key %v is not a string; quote it, as JSON would", at, k)
			}
		}
	case []any:
		for i, e := range v {
			if err := jsonKeys(e, at+"/"+strconv.Itoa(i)); err != nil {
				return err
			}
		}
	}
	return nil
}

// pointerEscape escapes one JSON Pointer token (RFC 6901), then the characters a URL fragment
// cannot carry as they are.
func pointerEscape(tok string) string {
	tok = strings.ReplaceAll(strings.ReplaceAll(tok, "~", "~0"), "/", "~1")
	return strings.NewReplacer("{", "%7B", "}", "%7D", "%", "%25").Replace(tok)
}

// lookup returns the value at a JSON Pointer of the document, given as unescaped tokens.
func lookup(doc any, toks ...string) (any, bool) {
	cur := doc
	for _, tok := range toks {
		switch v := cur.(type) {
		case map[string]any:
			var ok bool
			if cur, ok = v[tok]; !ok {
				return nil, false
			}
		case []any:
			i, err := strconv.Atoi(tok)
			if err != nil || i < 0 || i >= len(v) {
				return nil, false
			}
			cur = v[i]
		default:
			return nil, false
		}
	}
	return cur, true
}

// deref follows a local $ref and returns the object and the pointer tokens it sits at.
func deref(doc any, toks []string) (map[string]any, []string, error) {
	for range 8 {
		v, ok := lookup(doc, toks...)
		if !ok {
			return nil, nil, fmt.Errorf("#/%s: not in the document", strings.Join(toks, "/"))
		}
		m, ok := v.(map[string]any)
		if !ok {
			return nil, nil, fmt.Errorf("#/%s: not an object", strings.Join(toks, "/"))
		}
		ref, ok := m["$ref"].(string)
		if !ok {
			return m, toks, nil
		}
		if !strings.HasPrefix(ref, "#/") {
			return nil, nil, fmt.Errorf("#/%s: $ref %q is not local to the document", strings.Join(toks, "/"), ref)
		}
		toks = nil
		for _, t := range strings.Split(ref[2:], "/") {
			toks = append(toks, strings.ReplaceAll(strings.ReplaceAll(t, "~1", "/"), "~0", "~"))
		}
	}
	return nil, nil, errors.New("a $ref chain longer than 8")
}

// compileSpec walks every operation of the document and compiles every schema it names, so that
// a $ref that resolves nowhere, or a schema the compiler refuses, is an error here and not a
// response nobody can check.
func compileSpec(doc any) (*apiSpec, error) {
	c := jsonschema.NewCompiler()
	c.DefaultDraft(jsonschema.Draft2020)
	c.AssertFormat()
	if err := c.AddResource(specURL, doc); err != nil {
		return nil, err
	}
	compile := func(toks []string) (*jsonschema.Schema, error) {
		var b strings.Builder
		for _, t := range toks {
			b.WriteString("/" + pointerEscape(t))
		}
		return c.Compile(specURL + "#" + b.String())
	}
	s := &apiSpec{doc: doc, ops: map[string]*specOp{}, mux: http.NewServeMux()}
	var err error
	if s.errorSch, err = compile([]string{"components", "schemas", "Error"}); err != nil {
		return nil, fmt.Errorf("the Error schema: %w", err)
	}
	paths, ok := lookup(doc, "paths")
	if !ok {
		return nil, errors.New("no paths")
	}
	for p := range paths.(map[string]any) {
		for _, m := range specMethods {
			if _, ok := lookup(doc, "paths", p, m); !ok {
				continue
			}
			op := &specOp{pattern: strings.ToUpper(m) + " " + p, responses: map[int]specResponse{}}
			if req, toks, err := deref(doc, []string{"paths", p, m, "requestBody"}); err == nil {
				if _, ok := lookup(req, "content", "application/json", "schema"); !ok {
					return nil, fmt.Errorf("%s: the request body is not application/json", op.pattern)
				}
				if op.request, err = compile(append(toks, "content", "application/json", "schema")); err != nil {
					return nil, fmt.Errorf("%s: request schema: %w", op.pattern, err)
				}
			}
			responses, ok := lookup(doc, "paths", p, m, "responses")
			if !ok {
				return nil, fmt.Errorf("%s: no responses", op.pattern)
			}
			for code := range responses.(map[string]any) {
				status, err := strconv.Atoi(code)
				if err != nil || status < 100 || status > 599 {
					// "default" and "4XX" would let a status through that nobody wrote down.
					return nil, fmt.Errorf("%s: response %q is not one status code", op.pattern, code)
				}
				resp, toks, err := deref(doc, []string{"paths", p, m, "responses", code})
				if err != nil {
					return nil, fmt.Errorf("%s %d: %w", op.pattern, status, err)
				}
				content, _ := resp["content"].(map[string]any)
				if len(content) != 1 || content["application/json"] == nil {
					return nil, fmt.Errorf("%s %d: every answer is application/json and nothing else", op.pattern, status)
				}
				var r specResponse
				if r.schema, err = compile(append(toks, "content", "application/json", "schema")); err != nil {
					return nil, fmt.Errorf("%s %d: %w", op.pattern, status, err)
				}
				headers, _ := resp["headers"].(map[string]any)
				for name := range headers {
					h, _, err := deref(doc, append(slices.Clone(toks), "headers", name))
					if err != nil {
						return nil, fmt.Errorf("%s %d: header %s: %w", op.pattern, status, name, err)
					}
					if req, _ := h["required"].(bool); req {
						r.headers = append(r.headers, name)
					}
				}
				op.responses[status] = r
			}
			s.ops[op.pattern] = op
			s.mux.Handle(op.pattern, http.NotFoundHandler())
		}
	}
	return s, nil
}

// operation returns the operation of the spec a request to method and target would reach, or
// nil when it reaches none (the API's own 404 for the rest of /v1, or a refusal before routing).
func (s *apiSpec) operation(method, target string) *specOp {
	req := httptest.NewRequest(method, "http://lawang.test"+target, nil)
	if path.Clean(req.URL.Path) != req.URL.Path {
		return nil
	}
	_, pattern := s.mux.Handler(req)
	return s.ops[pattern]
}

// checkAgainstSpec holds one answer of the API to the spec: the status is one the spec lists
// for the operation, the body is valid against the schema the spec gives for that status, the
// headers the spec says are always there are there, and a request that succeeded was one the
// spec says the endpoint takes. It is called on every answer env.do sees, so every test of this
// package that talks to the API is also a test of the spec.
func checkAgainstSpec(t testing.TB, method, target string, reqBody []byte, r response) {
	t.Helper()
	s := spec(t)
	op := s.operation(method, target)
	if op == nil {
		// The rest of /v1: the spec's description says it is the API's own 404, after the
		// credential is checked.
		if r.status != http.StatusNotFound && r.status != http.StatusUnauthorized {
			t.Errorf("spec: %s %s is no operation, and answered %d, not 401 or 404", method, target, r.status)
		}
		if err := validateJSON(s.errorSch, r.body); err != nil {
			t.Errorf("spec: %s %s answered %d with a body that is not the Error schema: %v", method, target, r.status, err)
		}
		return
	}
	resp, ok := op.responses[r.status]
	if !ok {
		t.Errorf("spec: %s (%s) answered %d, which docs/api/openapi.yaml does not list for it", op.pattern, target, r.status)
		return
	}
	if err := validateJSON(resp.schema, r.body); err != nil {
		t.Errorf("spec: %s answered %d with a body its schema refuses: %v\n%s", op.pattern, r.status, err, r.body)
	}
	for _, h := range resp.headers {
		if r.header.Get(h) == "" {
			t.Errorf("spec: %s answered %d without the %s header the spec promises", op.pattern, r.status, h)
		}
	}
	if r.status < 300 && op.request != nil {
		if err := validateJSON(op.request, reqBody); err != nil {
			t.Errorf("spec: %s took a body its request schema refuses, so the schema is stricter than the API: %v\n%s",
				op.pattern, err, reqBody)
		}
	}
}

func validateJSON(sch *jsonschema.Schema, body []byte) error {
	inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("not JSON: %w", err)
	}
	err = sch.Validate(inst)
	var ve *jsonschema.ValidationError
	if errors.As(err, &ve) {
		return detailed{ve}
	}
	return err
}

// detailed prints a validation error in its detailed form, which names the keyword and the place
// in the body that failed, not only the schema.
type detailed struct{ *jsonschema.ValidationError }

func (d detailed) Error() string { return fmt.Sprintf("%#v", d.ValidationError) }
func (d detailed) Unwrap() error { return d.ValidationError }

func TestTheSpecIsAValidOpenAPI31Document(t *testing.T) {
	t.Parallel()
	s := spec(t) // every schema it names compiles, every $ref resolves, every status is explicit
	c := jsonschema.NewCompiler()
	for url, file := range metaSchemas {
		f, err := os.Open(file)
		if err != nil {
			t.Fatal(err)
		}
		doc, err := jsonschema.UnmarshalJSON(f)
		_ = f.Close()
		if err != nil {
			t.Fatalf("%s: %v", file, err)
		}
		if err := c.AddResource(url, doc); err != nil {
			t.Fatal(err)
		}
	}
	meta, err := c.Compile("https://spec.openapis.org/oas/3.1/schema-base/2022-10-07")
	if err != nil {
		t.Fatalf("the OpenAPI 3.1 meta-schema does not compile: %v", err)
	}
	if err := meta.Validate(s.doc); err != nil {
		t.Fatalf("docs/api/openapi.yaml is not a valid OpenAPI 3.1 document: %v", err)
	}
	if v, _ := lookup(s.doc, "openapi"); !strings.HasPrefix(fmt.Sprint(v), "3.1.") {
		t.Errorf("openapi is %v, want 3.1.x", v)
	}

	// The controls: the meta-schema refuses what is not one, so passing it means something. The
	// second is why schema-base is compiled and not schema: only it checks a Schema Object.
	for what, broken := range map[string]string{
		"no info.version and a response with no description": "openapi: 3.1.0\ninfo: {title: x}\npaths: {/v1/health: {get: {responses: {'200': {}}}}}\n",
		"a schema whose minLength is not a number":           "openapi: 3.1.0\ninfo: {title: x, version: v1}\ncomponents: {schemas: {X: {minLength: one}}}\n",
	} {
		doc, err := yamlToJSON([]byte(broken))
		if err != nil {
			t.Fatal(err)
		}
		if meta.Validate(doc) == nil {
			t.Errorf("the meta-schema took a document with %s", what)
		}
	}
}

// TestEveryExampleInTheSpecIsValid checks the examples of every request and response against
// their own schema, so that the spec cannot show an answer it says is impossible.
func TestEveryExampleInTheSpecIsValid(t *testing.T) {
	t.Parallel()
	s := spec(t)
	n := 0
	for _, op := range s.ops {
		method, p, _ := strings.Cut(op.pattern, " ")
		base := []string{"paths", p, strings.ToLower(method)}
		check := func(sch *jsonschema.Schema, toks []string, what string) {
			ex, ok := lookup(s.doc, append(toks, "content", "application/json", "example")...)
			if !ok {
				return
			}
			n++
			if err := sch.Validate(ex); err != nil {
				t.Errorf("%s, %s: the example is refused by its own schema: %v", op.pattern, what, err)
			}
		}
		if op.request != nil {
			_, toks, err := deref(s.doc, append(slices.Clone(base), "requestBody"))
			if err != nil {
				t.Fatal(err)
			}
			check(op.request, toks, "request")
		}
		for status, r := range op.responses {
			_, toks, err := deref(s.doc, append(slices.Clone(base), "responses", strconv.Itoa(status)))
			if err != nil {
				t.Fatal(err)
			}
			check(r.schema, toks, strconv.Itoa(status))
		}
	}
	if n < 10 {
		t.Errorf("only %d examples were found, so this test is not reading the spec", n)
	}
}

// routesOnly is an API built only to read its routing table: nothing here touches the database,
// the registry's providers or the vault, so neither has to be real.
func routesOnly(t *testing.T) *operator.API {
	t.Helper()
	reg, err := provider.NewRegistry(fake.New(regKey))
	if err != nil {
		t.Fatal(err)
	}
	api, err := operator.New(operator.Options{DB: &store.DB{}, Registry: reg, Vault: struct{ vault.Vault }{}})
	if err != nil {
		t.Fatal(err)
	}
	return api
}

// TestTheSpecAndTheMountedRoutesAgree is the drift test: the routes are the ones API.Routes
// returns, which is what serve hands to ingress.New, and every one of them must be an operation
// of the spec, and every operation of the spec one of them.
func TestTheSpecAndTheMountedRoutesAgree(t *testing.T) {
	t.Parallel()
	s := spec(t)
	mounted := map[string]bool{}
	for _, rt := range routesOnly(t).Routes() {
		if rt.Method == "" {
			// A route with no method answers every method, which no operation can describe. The
			// only ones the API may have are its own 404 for the rest of /v1, which the spec's
			// description covers; any other is an endpoint the spec cannot list.
			if rt.Path != "/v1" && rt.Path != "/v1/" {
				t.Errorf("route %s has no method, so docs/api/openapi.yaml cannot describe it: give it one", rt.Path)
			}
			continue
		}
		if strings.Contains(rt.Path, "...}") || strings.Contains(rt.Path, "{$}") {
			t.Errorf("route %s %s uses a net/http wildcard OpenAPI has no spelling for", rt.Method, rt.Path)
		}
		if strings.HasSuffix(rt.Path, "/") {
			// net/http matches it as a whole subtree, and OpenAPI reads it as one literal path.
			t.Errorf("route %s %s ends in a slash, so it answers a subtree the spec cannot describe", rt.Method, rt.Path)
		}
		mounted[rt.Method+" "+rt.Path] = true
	}
	if len(mounted) == 0 {
		t.Fatal("the API mounts no route with a method, so this test is not reading the routing table")
	}
	for pattern := range mounted {
		if s.ops[pattern] == nil {
			t.Errorf("the API mounts %s, and docs/api/openapi.yaml has no operation for it", pattern)
		}
	}
	for pattern := range s.ops {
		if !mounted[pattern] {
			t.Errorf("docs/api/openapi.yaml has %s, and the API mounts no such route", pattern)
		}
	}
}

// TestEveryPathParameterIsDeclared holds the path templates and their parameters together: a
// template variable with no parameter, or a parameter no template has, is a spec a client
// generator reads differently from the server.
func TestEveryPathParameterIsDeclared(t *testing.T) {
	t.Parallel()
	s := spec(t)
	vars := regexp.MustCompile(`\{([^}]+)\}`)
	for _, op := range s.ops {
		method, p, _ := strings.Cut(op.pattern, " ")
		if !strings.HasPrefix(p, "/v1/") {
			t.Errorf("%s: every operation is under /v1/", op.pattern)
		}
		want := map[string]bool{}
		for _, m := range vars.FindAllStringSubmatch(p, -1) {
			want[m[1]] = true
		}
		got := map[string]bool{}
		for _, at := range [][]string{{"paths", p, "parameters"}, {"paths", p, strings.ToLower(method), "parameters"}} {
			list, _ := lookup(s.doc, at...)
			params, _ := list.([]any)
			for i := range params {
				prm, _, err := deref(s.doc, append(slices.Clone(at), strconv.Itoa(i)))
				if err != nil {
					t.Fatalf("%s: parameter %d: %v", op.pattern, i, err)
				}
				if prm["in"] != "path" {
					continue
				}
				name, _ := prm["name"].(string)
				if req, _ := prm["required"].(bool); !req {
					t.Errorf("%s: path parameter %s is not required", op.pattern, name)
				}
				got[name] = true
			}
		}
		for name := range want {
			if !got[name] {
				t.Errorf("%s: {%s} has no path parameter", op.pattern, name)
			}
		}
		for name := range got {
			if !want[name] {
				t.Errorf("%s: path parameter %s is in no template", op.pattern, name)
			}
		}
	}
}
