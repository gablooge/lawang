package operator_test

import (
	"net/http"
	"strings"
	"testing"
)

// TestCurlStepTakesOnlyTheShapesTheReferenceUses holds the reference parser's refusals on their
// own, so that loosening one is a failing test and not something only a hand-edited README would
// show. Each refusal names why, and the reason is part of what is checked: a command refused for
// the wrong reason would pass again the moment the right check was dropped.
func TestCurlStepTakesOnlyTheShapesTheReferenceUses(t *testing.T) {
	t.Parallel()
	const auth = `-H @"$LAWANG_AUTH"`
	const json = `-H 'Content-Type: application/json'`
	for _, tc := range []struct {
		name, cmd      string
		method, target string
		auth           bool
		body           string
	}{
		{"a GET with the credential", `curl -sS ` + auth + ` "$LAWANG_API_URL/v1/health"`,
			http.MethodGet, "/v1/health", true, ""},
		{"a GET without it", `curl -sS "$LAWANG_API_URL/v1/health"`, http.MethodGet, "/v1/health", false, ""},
		{"a POST with a written body", `curl -sS ` + auth + ` ` + json + ` --data '{"provider":"clickup"}' "$LAWANG_API_URL/v1/connections"`,
			http.MethodPost, "/v1/connections", true, `{"provider":"clickup"}`},
		{"a DELETE", `curl -sS ` + auth + ` -X DELETE "$LAWANG_API_URL/v1/connections/clickup"`,
			http.MethodDelete, "/v1/connections/clickup", true, ""},
		{"a credential on stdin", `printf '{"credential":{"token":"%s"}}' "$CLICKUP_TOKEN" | curl -sS ` + auth + ` ` + json +
			` --data-binary @- "$LAWANG_API_URL/v1/connections/clickup/complete"`,
			http.MethodPost, "/v1/connections/clickup/complete", true, `{"credential":{"token":"` + referenceToken + `"}}`},
		{"the sink token on stdin, the shape #85 uses", `printf '{"endpoint":"https://memory.example.com/records","token":"%s"}' "$LAWANG_SINK_TOKEN" | curl -sS ` +
			auth + ` ` + json + ` -X PUT --data-binary @- "$LAWANG_API_URL/v1/sink"`,
			http.MethodPut, "/v1/sink", true, `{"endpoint":"https://memory.example.com/records","token":"` + referenceEnv["LAWANG_SINK_TOKEN"] + `"}`},
		{"a GET of the sink", `curl -sS ` + auth + ` "$LAWANG_API_URL/v1/sink"`, http.MethodGet, "/v1/sink", true, ""},
	} {
		t.Run("takes "+tc.name, func(t *testing.T) {
			t.Parallel()
			s, err := curlStep(tc.cmd)
			if err != nil {
				t.Fatalf("refused: %v", err)
			}
			if s.method != tc.method || s.target != tc.target || s.auth != tc.auth || string(s.body) != tc.body {
				t.Errorf("read %s %s auth=%v body=%q, want %s %s auth=%v body=%q",
					s.method, s.target, s.auth, s.body, tc.method, tc.target, tc.auth, tc.body)
			}
		})
	}

	const vars = "only $LAWANG_API_URL and $LAWANG_AUTH may appear"
	const word = "is not one the reference uses"
	for _, tc := range []struct{ name, cmd, says string }{
		{"an option it does not use", `curl -sS -k ` + auth + ` "$LAWANG_API_URL/v1/health"`, word},
		{"the operator token in a header", `curl -sS -H "Authorization: Bearer $LAWANG_OPERATOR_TOKEN" "$LAWANG_API_URL/v1/health"`, vars},
		{"the operator token next to the header file", `curl -sS ` + auth + ` -H "Authorization: Bearer $LAWANG_OPERATOR_TOKEN" "$LAWANG_API_URL/v1/providers"`, vars},
		{"a literal token in a header", `curl -sS -H 'Authorization: Bearer lwo_literal' "$LAWANG_API_URL/v1/health"`, word},
		{"-u", `curl -sS -u x:lwo_literal "$LAWANG_API_URL/v1/health"`, word},
		{"--user with a variable", `curl -sS --user "x:$LAWANG_OPERATOR_TOKEN" "$LAWANG_API_URL/v1/health"`, vars},
		{"--oauth2-bearer", `curl -sS --oauth2-bearer lwo_literal "$LAWANG_API_URL/v1/health"`, word},
		{"--oauth2-bearer with a variable", `curl -sS --oauth2-bearer "$LAWANG_OPERATOR_TOKEN" "$LAWANG_API_URL/v1/health"`, vars},
		{"a braced variable", `curl -sS ` + auth + ` "${LAWANG_API_URL}/v1/health"`, vars},
		{"a variable in the path", `curl -sS ` + auth + ` "$LAWANG_API_URL/v1/connections/$PROVIDER"`, vars},
		{"a variable spliced into a -d body", `curl -sS ` + auth + ` -d '{"credential":{"token":"'"$CLICKUP_TOKEN"'"}}' "$LAWANG_API_URL/v1/connections/clickup/complete"`, vars},
		{"a variable in a --data body", `curl -sS ` + auth + ` --data '{"credential":{"token":"$CLICKUP_TOKEN"}}' "$LAWANG_API_URL/v1/connections/clickup/complete"`, vars},
		{"a declared stdin token on the curl line", `curl -sS ` + auth + ` -H "X-Token: $LAWANG_SINK_TOKEN" "$LAWANG_API_URL/v1/sink"`, vars},
		{"a command substitution", `curl -sS ` + auth + ` "$LAWANG_API_URL/v1/health?t=$(cat /x/token)"`, vars},
		{"a backtick substitution", "curl -sS " + auth + " \"$LAWANG_API_URL/v1/providers?t=`cat</x/token`\"", "no backtick"},
		{"a backslash", `curl -sS ` + auth + ` \"$LAWANG_API_URL/v1/health\"`, "no backslash"},
		{"a query string", `curl -sS ` + auth + ` "$LAWANG_API_URL/v1/health?t=1"`, word},
		{"an assignment before curl", `LAWANG_OPERATOR_TOKEN=x curl -sS "$LAWANG_API_URL/v1/health"`, "a step is curl, or printf piped to curl"},
		{"a second command after ;", `curl -sS ` + auth + ` "$LAWANG_API_URL/v1/health"; wget x`, "no ; & |"},
		{"a redirection", `curl -sS ` + auth + ` "$LAWANG_API_URL/v1/health" > out`, "no ; & |"},
		{"a second pipe", `printf '{"t":"%s"}' "$CLICKUP_TOKEN" | curl -sS --data-binary @- "$LAWANG_API_URL/v1/sink" | tee x`, "no ; & |"},
		{"a --data body read from a file", `curl -sS ` + auth + ` --data '@/home/x/token' "$LAWANG_API_URL/v1/connections"`, "never read from a file"},
		{"a stdin variable nobody declared", `printf '{"t":"%s"}' "$LAWANG_OPERATOR_TOKEN" | curl -sS --data-binary @- "$LAWANG_API_URL/v1/sink"`, "has no value in referenceEnv"},
		{"two values in one printf", `printf '{"a":"%s","b":"%s"}' "$CLICKUP_TOKEN" | curl -sS --data-binary @- "$LAWANG_API_URL/v1/sink"`, "one %s"},
		{"a pipe curl does not read", `printf '{"t":"%s"}' "$CLICKUP_TOKEN" | curl -sS ` + auth + ` "$LAWANG_API_URL/v1/health"`, "does not read it"},
		{"a body from a file", `curl -sS ` + auth + ` --data-binary @sink.json "$LAWANG_API_URL/v1/sink"`, word},
		{"a body on stdin with nothing piped in", `curl -sS ` + auth + ` --data-binary @- "$LAWANG_API_URL/v1/sink"`, word},
		{"curl followed by a tab", "curl\t-sS " + auth + ` "$LAWANG_API_URL/v1/health"`, "a step is curl, or printf piped to curl"},
		{"no URL", `curl -sS ` + auth, "names no"},
		{"two URLs", `curl -sS ` + auth + ` "$LAWANG_API_URL/v1/health" "$LAWANG_API_URL/v1/providers"`, word},
	} {
		t.Run("refuses "+tc.name, func(t *testing.T) {
			t.Parallel()
			_, err := curlStep(tc.cmd)
			if err == nil {
				t.Fatal("taken")
			}
			if !strings.Contains(err.Error(), tc.says) {
				t.Errorf("refused with %q, want it refused because it says %q", err, tc.says)
			}
		})
	}
}

// TestTheOrderOfTimestampsIsCompared holds sameOrder on its own. In today's reference every
// timestamp shares an object with a created_at, so the per-object rule already orders them; a later
// step that shows an updated_at alone would rely on this check.
func TestTheOrderOfTimestampsIsCompared(t *testing.T) {
	t.Parallel()
	read := func(n *normalizer, bodies ...string) {
		for _, b := range bodies {
			if _, err := n.normalize([]byte(b)); err != nil {
				t.Fatal(err)
			}
		}
	}
	answers, same, reversed := newNormalizer(false), newNormalizer(true), newNormalizer(true)
	read(answers, `{"updated_at":"2026-11-29T09:00:00Z"}`, `{"updated_at":"2026-11-29T09:00:02Z"}`)
	read(same, `{"updated_at":"2026-11-29T10:00:00Z"}`, `{"updated_at":"2026-11-29T10:00:05Z"}`)
	read(reversed, `{"updated_at":"2026-11-29T10:00:05Z"}`, `{"updated_at":"2026-11-29T10:00:00Z"}`)
	if err := sameOrder(answers, same); err != nil {
		t.Errorf("two timestamps in the same order: %v", err)
	}
	if sameOrder(answers, reversed) == nil {
		t.Error("an example whose second timestamp is before its first was taken")
	}
	_, err := newNormalizer(true).normalize([]byte(`{"created_at":"2026-11-29T10:00:05Z","updated_at":"2026-11-29T10:00:00Z"}`))
	if err == nil {
		t.Error("an updated_at before its created_at was taken")
	}
}

// TestEveryShLineIsAStepOrASetupLine holds classifyLine: which sh lines are steps (they run curl,
// however its name is spelled, so curlStep must take them) and which are setup lines, and the
// setup lines it refuses, each for its reason.
func TestEveryShLineIsAStepOrASetupLine(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		line string
		step bool
	}{
		// The setup lines the reference has.
		{`export LAWANG_OPERATOR_TOKEN="$(lawang operator issue acme)"`, false},
		{`export LAWANG_API_URL=http://localhost:8080`, false},
		{`umask 077`, false},
		{`LAWANG_AUTH="$(mktemp)"`, false},
		{`printf 'Authorization: Bearer %s\n' "$LAWANG_OPERATOR_TOKEN" > "$LAWANG_AUTH"`, false},
		// Prose that names a client is not a command that runs one.
		{`echo "start the http server first, then curl it"`, false},
		// The steps, and curl however it is reached.
		{`curl -sS "$LAWANG_API_URL/v1/health"`, true},
		{`printf '{"t":"%s"}' "$CLICKUP_TOKEN" | curl -sS --data-binary @- "$LAWANG_API_URL/v1/sink"`, true},
		{"curl\t-sS \"$LAWANG_API_URL/v1/health\"", true},
		{`/usr/bin/curl -sS "$LAWANG_API_URL/v1/health"`, true},
		{`X=1 curl -sS "$LAWANG_API_URL/v1/health"`, true},
		{`export X="$(curl -sS "$LAWANG_API_URL/v1/health")"`, true},
		{"export X=\"`curl -sS \"$LAWANG_API_URL/v1/health\"`\"", true},
		{`true; curl -sS "$LAWANG_API_URL/v1/health"`, true},
	} {
		step, err := classifyLine(tc.line)
		if err != nil || step != tc.step {
			t.Errorf("%s: step %v, %v; want step %v and no error", tc.line, step, err, tc.step)
		}
	}

	for _, tc := range []struct{ name, line, says string }{
		{"a quoted curl", `'curl' -sS -H "Authorization: Bearer $LAWANG_OPERATOR_TOKEN" "$LAWANG_API_URL/v1/health"`, "is quoted"},
		{"a double-quoted curl", `"curl" -sS "$LAWANG_API_URL/v1/health"`, "is quoted"},
		{"curl through a variable", `C=curl; $C -sS -H "Authorization: Bearer $LAWANG_OPERATOR_TOKEN" "$LAWANG_API_URL/v1/health"`, "named by a variable"},
		{"curl through a braced variable", `"${C}" -sS "$LAWANG_API_URL/v1/health"`, "named by a variable"},
		{"wget", `wget --header="Authorization: Bearer $LAWANG_OPERATOR_TOKEN" http://x/v1/health`, "wget is run here"},
		{"wget by path", `/usr/bin/wget -q http://x/v1/health`, "wget is run here"},
		{"wget behind sudo", `sudo wget -q http://x/v1/health`, "wget is run here"},
		{"nc in a pipe", `printf x | nc localhost 8080`, "nc is run here"},
		{"httpie in a substitution", `export X="$(http GET localhost:8080/v1/health)"`, "http is run here"},
		{"bash's /dev/tcp", `exec 3<>/dev/tcp/localhost/8080`, "/dev/tcp"},
		{"the operator token elsewhere", `echo "$LAWANG_OPERATOR_TOKEN" > token.txt`, "only the printf"},
	} {
		if _, err := classifyLine(tc.line); err == nil || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: %v, want it refused because it says %q", tc.name, err, tc.says)
		}
	}
}

// TestTheReferenceParserRefusesWhatClassifyLineRefuses drives parseReference with small
// references, so that its use of classifyLine and curlStep is held too, and not only the two
// functions on their own.
func TestTheReferenceParserRefusesWhatClassifyLineRefuses(t *testing.T) {
	t.Parallel()
	const fence = "```"
	step := fence + "sh\ncurl -sS -H @\"$LAWANG_AUTH\" \"$LAWANG_API_URL/v1/health\"\n" + fence + "\n\n" +
		"<!-- response: GET /v1/health 200 -->\n" + fence + "json\n{\"status\":\"ok\",\"tenant\":\"acme\"}\n" + fence + "\n"
	steps, err := parseReference(strings.NewReader(step))
	if err != nil || len(steps) != 1 || steps[0].target != "/v1/health" || !steps[0].auth {
		t.Fatalf("the control: %+v, %v; want the one step", steps, err)
	}
	for name, tc := range map[string]struct{ text, says string }{
		"a wget setup line": {fence + "sh\nwget -q http://x/v1/health\n" + fence + "\n" + step, "2: wget is run here"},
		"a quoted curl":     {fence + "sh\n'curl' -sS \"$LAWANG_API_URL/v1/health\"\n" + fence + "\n" + step, "2: the program 'curl' is quoted"},
		"a curl step the parser refuses": {strings.Replace(step, `-H @"$LAWANG_AUTH"`, `-H "Authorization: Bearer $LAWANG_OPERATOR_TOKEN"`, 1),
			"2: the curl command names $LAWANG_OPERATOR_TOKEN"},
		"a step with no example": {fence + "sh\ncurl -sS \"$LAWANG_API_URL/v1/health\"\n" + fence + "\n" + fence + "sh\numask 077\n" + fence + "\n",
			"a curl command with no response marker"},
	} {
		if _, err := parseReference(strings.NewReader(tc.text)); err == nil || !strings.Contains(err.Error(), tc.says) {
			t.Errorf("%s: %v, want it refused saying %q", name, err, tc.says)
		}
	}
}
