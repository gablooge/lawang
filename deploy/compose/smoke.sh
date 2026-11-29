#!/bin/sh
# make compose-smoke: start a throwaway copy of the compose stack, check what backlog item B27
# promises of it, and remove it again, volume and secrets included.
#
#   sh deploy/compose/smoke.sh [VERSION]
#
# It runs under its own project name, its own image tag, its own loopback ports and its own
# freshly generated secrets, so it never touches the stack "make compose-up" runs. It needs
# Docker and a POSIX shell, and nothing else: every HTTP check runs inside the stack's own
# network, from the Postgres container, which carries busybox wget (the Lawang image and the
# fakes are distroless and carry no client at all).
set -eu

version=${1:-smoke}
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../.." && pwd)

# Compose lets the calling shell's variables win over the env file, so a value exported in this
# shell would leak into the throwaway stack and could make check 1 pass for the wrong reason.
unset LAWANG_ENV LAWANG_VAULT_KEY LAWANG_COMPOSE_DB_PASSWORD LAWANG_COMPOSE_POSTGRES_PASSWORD \
	LAWANG_COMPOSE_IMAGE LAWANG_COMPOSE_FAKES_IMAGE LAWANG_COMPOSE_HTTP_PORT LAWANG_VERSION \
	LAWANG_LOG_FORMAT LAWANG_LOG_LEVEL

project=lawang-smoke
image=lawang:smoke
fakes=lawang-fakes:smoke
tmp=$(mktemp -d)
envfile="$tmp/env"

dc() {
	docker compose --project-directory "$root" --project-name "$project" --env-file "$envfile" "$@"
}

cleanup() {
	status=$?
	if [ "$status" -ne 0 ]; then
		echo "smoke: FAILED; the stack's logs follow" >&2
		dc logs --no-color >&2 || true
	fi
	dc down --volumes --remove-orphans >/dev/null 2>&1 || true
	rm -rf "$tmp"
	exit "$status"
}
trap cleanup EXIT

fail() {
	echo "smoke: FAILED: $*" >&2
	exit 1
}
pass() {
	echo "smoke: ok: $*"
}

# 0. Everything that builds or tests Lawang in a container uses the Go that CI uses: the release
# go.mod's toolchain line names, from one pinned image (the Dockerfile says why that release and
# why the digest). The Lawang image, the fakes image and the acceptance service must agree with
# go.mod and with each other, and the digest must be that release: a GO_VERSION raised without
# its digest would otherwise go on building with the old Go while naming the new one.
want=$(sed -n 's/^toolchain go\([0-9][0-9.]*\)$/\1/p' "$root/go.mod")
[ -n "$want" ] || fail "go.mod has no toolchain line naming a Go release"
builder() { # builder FILE prints "GO_VERSION digest" of the file's build stage, "?" for a missing one
	v=$(sed -n 's/^ARG GO_VERSION=\([0-9][0-9.]*\)$/\1/p' "$1")
	d=$(sed -n 's/^FROM golang:${GO_VERSION}-alpine@\(sha256:[0-9a-f]\{64\}\) AS build$/\1/p' "$1")
	echo "${v:-?} ${d:-?}"
}
lawang_go=$(builder "$root/Dockerfile")
fakes_go=$(builder "$here/fakes.Dockerfile")
acceptance_go=$(sed -n 's/^    image: golang:\([0-9][0-9.]*\)-alpine@\(sha256:[0-9a-f]\{64\}\)$/\1 \2/p' "$root/compose.yaml")
digest=${lawang_go#* }
[ "$lawang_go" = "$want $digest" ] && [ "$digest" != "?" ] ||
	fail "the Dockerfile builds with '$lawang_go' (Go and digest), and go.mod's toolchain is go$want"
[ "$fakes_go" = "$lawang_go" ] ||
	fail "fakes.Dockerfile builds with '$fakes_go', and the Dockerfile with '$lawang_go'"
[ "$acceptance_go" = "$lawang_go" ] ||
	fail "compose.yaml's acceptance service runs '${acceptance_go:-?}', and the Dockerfile builds with '$lawang_go'"
got=$(docker run --rm --pull missing "golang@$digest" go env GOVERSION) ||
	fail "golang@$digest could not be run"
[ "$got" = "go$want" ] || fail "golang@$digest is $got, not go$want"
pass "the images build and test with go$want, go.mod's toolchain, from one digest that is that release"

# 1. Without the generated secrets compose refuses to start, and says which variable is missing.
: >"$envfile"
if out=$(dc config --quiet 2>&1); then
	fail "compose accepted a stack with no secrets"
fi
case $out in
*"LAWANG_VAULT_KEY is missing a value"*) ;;
*) fail "compose refused the stack, but not for the missing LAWANG_VAULT_KEY" ;;
esac
pass "compose refuses to start without LAWANG_VAULT_KEY and the database password"

# 2. The generator writes the secrets owner-only and refuses to overwrite them.
rm -f "$envfile"
sh "$here/gen-env.sh" "$envfile" >/dev/null
mode=$(ls -l "$envfile" | cut -c1-10)
[ "$mode" = "-rw-------" ] || fail "the env file is $mode, not owner-only"
if sh "$here/gen-env.sh" "$envfile" 2>/dev/null; then
	fail "gen-env.sh overwrote an existing env file"
fi
{
	echo "LAWANG_COMPOSE_IMAGE=$image"
	echo "LAWANG_COMPOSE_FAKES_IMAGE=$fakes"
	echo "LAWANG_VERSION=$version"
	echo "LAWANG_COMPOSE_HTTP_PORT=${LAWANG_SMOKE_HTTP_PORT:-18080}"
} >>"$envfile"
pass "gen-env.sh writes an owner-only file and will not overwrite it"

# 3. The stack comes up: Postgres healthy, the migrations applied, serve, the worker and the two
# fakes running.
dc up --build --detach --wait --quiet-pull >/dev/null 2>&1 || fail "docker compose up did not come up"
pass "docker compose up: postgres, migrate, serve, worker, fake-clickup and stub-sink"

# 4. The image: the version from the linker, a non-root user, and a static binary. The final
# stage is distroless "static", which has no libc, so a binary that runs there links none.
got=$(docker run --rm "$image" version)
[ "$got" = "$version" ] || fail "lawang version printed $got, not $version"
# Non-root means a numeric uid other than 0, for the image and for the container compose runs:
# an empty user is root, and so is a name, as far as anything that cannot read /etc/passwd knows.
nonroot() {
	uid=${1%%:*}
	case $uid in
	'' | *[!0-9]*) return 1 ;;
	esac
	[ "$uid" -ne 0 ]
}
user=$(docker image inspect --format '{{.Config.User}}' "$image")
nonroot "$user" || fail "the image runs as '$user', which is not a numeric non-root uid"
cuser=$(docker inspect --format '{{.Config.User}}' "$(dc ps --quiet serve)")
nonroot "$cuser" || fail "the serve container runs as '$cuser', which is not a numeric non-root uid"
pass "the image prints the linker's version ($version), runs as uid ${user%%:*} and has no libc"

# 5. Production still refuses to start without a vault key, in the image as in the binary.
if out=$(docker run --rm -e LAWANG_DATABASE_URL=postgres://lawang@localhost/lawang "$image" serve 2>&1); then
	fail "serve started in production with no LAWANG_VAULT_KEY"
fi
case $out in
*"LAWANG_VAULT_KEY: required in production"*) ;;
*) fail "serve refused to start, but not for the missing LAWANG_VAULT_KEY" ;;
esac
pass "production refuses to start without LAWANG_VAULT_KEY"

# 6. The migrations ran as the application role, and the bootstrap left it an ordinary role.
code=$(docker inspect --format '{{.State.ExitCode}}' "$(dc ps --all --quiet migrate)")
[ "$code" = 0 ] || fail "migrate exited $code"
dc logs --no-color migrate | grep -q "migrations applied" || fail "migrate did not report its migrations"
psql() {
	dc exec -T postgres psql -v ON_ERROR_STOP=1 -U postgres -d lawang -tAc "$1"
}
[ "$(psql "SELECT rolsuper OR rolbypassrls FROM pg_roles WHERE rolname = 'lawang'")" = f ] ||
	fail "the role lawang is a superuser or bypasses row-level security"
tables=$(psql "SELECT count(*) FROM pg_tables WHERE schemaname = 'lawang'")
[ "$tables" -gt 0 ] || fail "the schema lawang has no tables"
[ "$(psql "SELECT count(*) FROM pg_tables WHERE schemaname = 'lawang' AND tableowner <> 'lawang'")" = 0 ] ||
	fail "a table in the schema lawang is not owned by the role lawang"
pass "migrate exited 0 and the $tables tables belong to the ordinary role lawang"

# 7. serve answers /healthz inside the stack, and is published on loopback only.
probe() {
	dc exec -T postgres wget -q -S -T 5 -O - "$@" 2>&1 || true
}
# answers200 NEEDLE ARGS...: a 200 whose body holds NEEDLE. wget -S writes the status line to
# stderr and the body to stdout, and the two can arrive in either order, so they are matched
# separately and never as one ordered pattern.
answers200() {
	needle=$1
	shift
	out=$(probe "$@")
	case $out in *"HTTP/1.1 200"*) ;; *) return 1 ;; esac
	case $out in *"$needle"*) ;; *) return 1 ;; esac
}
# serve binds its socket only after the database preflight, and compose reports it up as soon as
# the process runs, so the first probe may find nothing listening yet. Fifteen seconds is plenty.
tries=0
until answers200 ok http://serve:8080/healthz; do
	tries=$((tries + 1))
	[ "$tries" -lt 30 ] || fail "serve did not answer /healthz with 200 ok"
	sleep 0.5
done
published=$(dc port serve 8080)
case $published in
127.0.0.1:*) ;;
*) fail "serve is published on $published, not on loopback only" ;;
esac
# An unpublished port is printed as ":0".
pg=$(dc port postgres 5432 2>/dev/null || true)
case $pg in
*:[1-9]*) fail "Postgres is published on $pg; nothing outside the stack should reach it" ;;
esac
pass "serve answers /healthz and is published on $published, and Postgres is not published"

# 7b. The operator API is mounted, and asks for a credential before anything else.
case $(probe http://serve:8080/v1/health) in
*"HTTP/1.1 401"*) ;;
*) fail "serve did not answer /v1/health without a credential with 401" ;;
esac
pass "the /v1 operator API is mounted and refuses a request with no credential"

# 7c. The worker is wired: it is running, and it says it is draining, which it does only once the
# database, the vault, the provider registry and the drain have all been built.
tries=0
until dc logs --no-color worker 2>/dev/null | grep -q "msg=draining"; do
	tries=$((tries + 1))
	[ "$tries" -lt 30 ] || fail "the worker never started draining"
	sleep 0.5
done
[ "$(docker inspect --format '{{.State.Running}}' "$(dc ps --quiet worker)")" = true ] ||
	fail "the worker is not running"
[ "$(docker inspect --format '{{.HostConfig.RestartPolicy.Name}}' "$(dc ps --quiet worker)")" = unless-stopped ] ||
	fail "the worker's restart policy is not unless-stopped"
# Each of the two on its own: grepping both logs at once would let one service's line stand in for
# the other's.
for service in serve worker; do
	for switch in LAWANG_INSECURE_SINKS LAWANG_INSECURE_PROVIDER_APIS; do
		dc logs --no-color "$service" | grep -q "$switch is true" ||
			fail "$service runs with $switch and did not warn about it"
	done
done
pass "the worker is draining, restarts unless stopped, and the insecure switches are announced"

# 7d. The renewal sweep runs in the worker, beside the drain (B19, ADR 20), and nowhere else: a
# sweep started by serve as well would be a second process taking the same lock.
dc logs --no-color worker | grep -q 'msg="sweep started".* sweep=renewal' ||
	fail "the worker did not start the renewal sweep"
if dc logs --no-color serve | grep -q "sweep started"; then
	fail "serve started a renewal sweep, which is the worker's"
fi
pass "the worker runs the renewal sweep, and serve does not"

# 8. The fake ClickUp API answers the fixtures to an account it holds, and refuses what the real
# one refuses. The account is added on the control port, which is not published either.
task=/api/v2/task/86a1b2
auth="Authorization: a-token-of-this-check"
case $(probe --header "Content-Type: application/json" \
	--post-data '{"name":"smoke","token":"a-token-of-this-check","teams":["900"]}' http://fake-clickup:9090/accounts) in
*"HTTP/1.1 204"*) ;;
*) fail "the fake ClickUp's control did not take an account" ;;
esac
# "team_id" is in the task document and not in the comments one, so a swapped alias is caught.
answers200 '"team_id"' --header "$auth" "http://fake-clickup:8080$task" ||
	fail "the fake ClickUp API did not answer the fixture task"
answers200 '"comments"' --header "$auth" "http://fake-clickup:8080$task/comment" ||
	fail "the fake ClickUp API did not answer the fixture comments"
case $(probe "http://fake-clickup:8080$task") in
*"HTTP/1.1 401"*) ;;
*) fail "the fake ClickUp API answered a request with no Authorization header" ;;
esac
case $(probe --header "Authorization: a-token-nobody-added" "http://fake-clickup:8080$task") in
*"HTTP/1.1 401"*) ;;
*) fail "the fake ClickUp API answered a token no account holds" ;;
esac
# Near misses as well as another task: fakeClickUp in the acceptance harness switches on the exact
# path, so a provider that built a wrong path with the right prefix must not be shown hydrating.
for path in /api/v2/task/0000 /api/v2/task/86a1b2x /api/v2/task/86a1b2/ \
	/api/v2/task/86a1b2/attachment /api/v2/task/86a1b2/comment/x /api/v2/task/86a1b2/commentx \
	/api/v2/task /api/v2/task/; do
	case $(probe --header "$auth" "http://fake-clickup:8080$path") in
	*"HTTP/1.1 404"*) ;;
	*) fail "the fake ClickUp API did not answer 404 for $path" ;;
	esac
done
case $(probe --header "$auth" --post-data '{}' "http://fake-clickup:8080$task") in
*"HTTP/1.1 405"*) ;;
*) fail "the fake ClickUp API answered a POST" ;;
esac
# It counted the account's calls, which is what the M1 suite reads.
answers200 '"GET /api/v2/task/86a1b2"' http://fake-clickup:9090/accounts/smoke/calls ||
	fail "the fake ClickUp's control did not count the account's calls"
for service in fake-clickup stub-sink; do
	for port in 8080 9090; do
		p=$(dc port "$service" "$port" 2>/dev/null || true)
		case $p in
		*:[1-9]*) fail "$service publishes $port on $p; nothing outside the stack should reach it" ;;
		esac
	done
done
pass "the fake ClickUp API answers the fixtures and refuses no token or an unknown one (401), another task or a near-miss path (404) and a POST (405), counts each account's calls, and neither fake is published"

# 8b. The stub sink refuses a request that does not carry a tenant's token, as a receiver must.
case $(probe --header "Content-Type: application/json" --post-data '{"v":1,"records":[]}' http://stub-sink:8080/records) in
*"HTTP/1.1 401"*) ;;
*) fail "the stub sink took a request with no token" ;;
esac
pass "the stub sink refuses a request with no token (401)"

# 9. The hardening compose.yaml claims, on the containers that actually ran: a read-only root, every
# capability dropped, no way to gain privileges, and for the Lawang services the uid 65532.
hardened() {
	service=$1
	id=$(dc ps --all --quiet "$service")
	[ -n "$id" ] || fail "there is no $service container to inspect"
	[ "$(docker inspect --format '{{.HostConfig.ReadonlyRootfs}}' "$id")" = true ] ||
		fail "the $service container's root filesystem is writable"
	[ "$(docker inspect --format '{{join .HostConfig.CapDrop ","}}' "$id")" = ALL ] ||
		fail "the $service container does not drop every capability"
	case ,$(docker inspect --format '{{join .HostConfig.SecurityOpt ","}}' "$id"), in
	*,no-new-privileges:true,* | *,no-new-privileges,*) ;;
	*) fail "the $service container can gain privileges (no no-new-privileges)" ;;
	esac
	# CapDrop says what compose asked to remove, not what is left: cap_add puts capabilities back
	# and privileged hands over all of them (and turns off seccomp) with CapDrop still ALL.
	[ "$(docker inspect --format '{{.HostConfig.Privileged}}' "$id")" = false ] ||
		fail "the $service container is privileged"
	[ "$(docker inspect --format '{{len .HostConfig.CapAdd}}' "$id")" = 0 ] ||
		fail "the $service container adds capabilities back"
}
for service in migrate serve worker fake-clickup stub-sink; do
	hardened "$service"
done

# What the running processes are actually left with, read from the kernel: /proc/1/status of the
# container, from a throwaway container that shares its PID namespace (the Lawang image and the
# fakes have no cat, and migrate has already exited). The helper runs the image the stack's
# Postgres is running, read from that container rather than written here again, and it is itself
# held to everything it checks: no capability, no privilege to gain, no network, a read-only root.
# Every capability set must be empty, the bounding set included, and no_new_privs must be on.
helper=$(docker inspect --format '{{.Config.Image}}' "$(dc ps --quiet postgres)")
[ -n "$helper" ] || fail "cannot read the image the Postgres container runs"
for service in serve worker fake-clickup stub-sink; do
	status=$(docker run --rm --pid "container:$(dc ps --quiet "$service")" --entrypoint cat \
		--cap-drop ALL --security-opt no-new-privileges --network none --read-only --user 65532:65532 \
		"$helper" /proc/1/status)
	for field in CapInh CapPrm CapEff CapBnd CapAmb; do
		value=$(printf '%s\n' "$status" | sed -n "s/^$field:[[:space:]]*//p")
		[ "$value" = 0000000000000000 ] ||
			fail "the $service process has $field ${value:-unreadable}, not an empty set"
	done
	[ "$(printf '%s\n' "$status" | sed -n 's/^NoNewPrivs:[[:space:]]*//p')" = 1 ] ||
		fail "the $service process does not have no_new_privs set"
done
for service in migrate serve worker fake-clickup stub-sink; do
	cu=$(docker inspect --format '{{.Config.User}}' "$(dc ps --all --quiet "$service")")
	[ "$cu" = "65532:65532" ] || fail "the $service container runs as '$cu', not 65532:65532"
done
pass "migrate, serve, worker, fake-clickup and stub-sink run read-only, unprivileged, as 65532, with no capability added back and no-new-privileges, and the running ones hold empty capability sets (bounding included)"

echo "smoke: all checks passed"
