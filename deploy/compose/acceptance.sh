#!/bin/sh
# make compose-acceptance: the M1 acceptance suite against a throwaway copy of the compose stack
# (backlog item B27's "Done when"), with nothing on the machine but Docker and a POSIX shell.
#
#   sh deploy/compose/acceptance.sh [VERSION]
#
# It runs under its own project name, image tags, loopback port and freshly generated secrets,
# like make compose-smoke, so it never touches the stack "make compose-up" runs, and it removes
# everything again, volume included.
#
# Two steps after the stack is up:
#
#   1. The operator's path, inside the stack: "lawang operator issue" for a tenant, then
#      "lawang sink" and "lawang connect clickup", run from serve's own network namespace (they
#      send the operator token over plain http only to a loopback address). Every secret travels
#      in the environment of the one docker command that needs it, as -e NAME with no value, and
#      is on no command line. The ClickUp token and the sink token are made up here for the
#      stack's fakes, which are told about them on their control ports.
#   2. The suite itself, internal/acceptance/compose_*_test.go, in the stack's "acceptance"
#      container (compose.yaml says what it mounts and reaches).
set -eu

version=${1:-acceptance}
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../.." && pwd)

# As in smoke.sh: the calling shell's variables would otherwise win over the env file.
unset LAWANG_ENV LAWANG_VAULT_KEY LAWANG_COMPOSE_DB_PASSWORD LAWANG_COMPOSE_POSTGRES_PASSWORD \
	LAWANG_COMPOSE_IMAGE LAWANG_COMPOSE_FAKES_IMAGE LAWANG_COMPOSE_HTTP_PORT LAWANG_VERSION \
	LAWANG_LOG_FORMAT LAWANG_LOG_LEVEL LAWANG_API_URL LAWANG_OPERATOR_TOKEN LAWANG_CONNECT_TOKEN \
	LAWANG_SINK_ENDPOINT LAWANG_SINK_TOKEN

project=lawang-acceptance
image=lawang:acceptance
tmp=$(mktemp -d)
envfile="$tmp/env"

dc() {
	docker compose --project-directory "$root" --project-name "$project" --env-file "$envfile" "$@"
}

cleanup() {
	status=$?
	if [ "$status" -ne 0 ]; then
		echo "acceptance: FAILED; the stack's logs follow" >&2
		dc logs --no-color serve worker fake-clickup stub-sink >&2 || true
	fi
	dc --profile acceptance down --volumes --remove-orphans >/dev/null 2>&1 || true
	rm -rf "$tmp"
	exit "$status"
}
trap cleanup EXIT

fail() {
	echo "acceptance: FAILED: $*" >&2
	exit 1
}
pass() {
	echo "acceptance: ok: $*"
}

hex() {
	head -c "$1" /dev/urandom | od -An -v -tx1 | tr -d ' \n'
}

sh "$here/gen-env.sh" "$envfile" >/dev/null
{
	echo "LAWANG_COMPOSE_IMAGE=$image"
	echo "LAWANG_COMPOSE_FAKES_IMAGE=lawang-fakes:acceptance"
	echo "LAWANG_VERSION=$version"
	echo "LAWANG_COMPOSE_HTTP_PORT=${LAWANG_ACCEPTANCE_HTTP_PORT:-18090}"
} >>"$envfile"

dc up --build --detach --wait --quiet-pull >/dev/null 2>&1 || fail "docker compose up did not come up"
pass "the stack is up: postgres, migrate, serve, worker, fake-clickup and stub-sink"

# 1. The operator's path. A control request from inside the stack, from the Postgres container,
# which carries busybox wget; the fakes' control ports are not published.
control() {
	dc exec -T postgres wget -q -S -T 5 -O - --header "Content-Type: application/json" --post-data "$2" "$1" 2>&1 || true
}
tenant=t_compose_operator
LAWANG_CONNECT_TOKEN=pk_$(hex 16)
LAWANG_SINK_TOKEN=sink_$(hex 16)
LAWANG_SINK_ENDPOINT=http://stub-sink:8080/records
LAWANG_API_URL=http://127.0.0.1:8080
export LAWANG_CONNECT_TOKEN LAWANG_SINK_TOKEN LAWANG_SINK_ENDPOINT LAWANG_API_URL
case $(control http://fake-clickup:9090/accounts \
	"{\"name\":\"$tenant\",\"token\":\"$LAWANG_CONNECT_TOKEN\",\"teams\":[\"9900\"]}") in
*"HTTP/1.1 204"*) ;;
*) fail "the fake ClickUp did not take the operator's account" ;;
esac
case $(control http://stub-sink:9090/tenants "{\"tenant\":\"$tenant\",\"token\":\"$LAWANG_SINK_TOKEN\"}") in
*"HTTP/1.1 204"*) ;;
*) fail "the stub sink did not take the operator's tenant" ;;
esac

LAWANG_OPERATOR_TOKEN=$(dc run --rm --no-deps -T serve operator issue "$tenant" 2>/dev/null) ||
	fail "lawang operator issue failed"
case $LAWANG_OPERATOR_TOKEN in
lwo_*) ;;
*) fail "lawang operator issue printed something that is not an operator token" ;;
esac
export LAWANG_OPERATOR_TOKEN
serve=$(dc ps --quiet serve)
# Retry once serve listens: compose reports it up as soon as its process runs.
in_serve() {
	docker run --rm --network "container:$serve" --read-only --cap-drop ALL --security-opt no-new-privileges \
		-e LAWANG_API_URL -e LAWANG_OPERATOR_TOKEN "$@"
}
tries=0
until out=$(in_serve -e LAWANG_SINK_ENDPOINT -e LAWANG_SINK_TOKEN "$image" sink 2>&1); do
	tries=$((tries + 1))
	[ "$tries" -lt 30 ] || fail "lawang sink failed: $out"
	sleep 0.5
done
[ "$out" = "sink configured: http at http://stub-sink:8080" ] || fail "lawang sink printed: $out"
out=$(in_serve -e LAWANG_CONNECT_TOKEN "$image" connect clickup 2>&1) || fail "lawang connect failed: $out"
case $out in
"connected clickup: active, 1 subscriptions"*"covers 9900"*) ;;
*) fail "lawang connect printed: $out" ;;
esac
for secret in "$LAWANG_OPERATOR_TOKEN" "$LAWANG_CONNECT_TOKEN" "$LAWANG_SINK_TOKEN"; do
	if dc logs --no-color serve worker 2>&1 | grep -qF "$secret"; then
		fail "a token of the operator's path is in the stack's logs"
	fi
done
unset LAWANG_OPERATOR_TOKEN LAWANG_CONNECT_TOKEN LAWANG_SINK_TOKEN
pass "lawang operator issue, lawang sink and lawang connect clickup set up a tenant inside the stack, and no token reached a log"

# 2. The suite.
if ! dc --profile acceptance run --rm --no-deps -T acceptance >"$tmp/suite.log" 2>&1; then
	grep -v '^go: downloading' "$tmp/suite.log" >&2 || true
	fail "the M1 acceptance suite failed against the stack"
fi
grep -E '^(=== RUN|--- |PASS|FAIL|ok )' "$tmp/suite.log" || true
# A suite that skipped is not a suite that passed: every clause has to have run.
if grep -q -- '--- SKIP' "$tmp/suite.log"; then
	fail "the suite skipped instead of running against the stack"
fi
passed=$(grep -c -- '--- PASS: TestCompose' "$tmp/suite.log" || true)
# Five clauses, the third in two tests: the crash before the receiver stored anything and the
# crash after it stored everything.
[ "$passed" -eq 6 ] || fail "$passed of the 6 tests of M1's 5 clauses passed against the stack"
pass "the M1 acceptance suite passed against the compose stack: 6 tests, all 5 clauses"
echo "acceptance: all checks passed"
