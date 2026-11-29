#!/bin/sh
# make compose-smoke: start a throwaway copy of the compose stack, check what backlog item B27
# promises of it, and remove it again, volume and secrets included.
#
#   sh deploy/compose/smoke.sh [VERSION]
#
# It runs under its own project name, its own image tag, its own loopback ports and its own
# freshly generated secrets, so it never touches the stack "make compose-up" runs. It needs
# Docker and a POSIX shell, and nothing else: every HTTP check runs inside the stack's own
# network, from the fake ClickUp container, which carries busybox wget.
set -eu

version=${1:-smoke}
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../.." && pwd)

# Compose lets the calling shell's variables win over the env file, so a value exported in this
# shell would leak into the throwaway stack and could make check 1 pass for the wrong reason.
unset LAWANG_ENV LAWANG_VAULT_KEY LAWANG_COMPOSE_DB_PASSWORD LAWANG_COMPOSE_POSTGRES_PASSWORD \
	LAWANG_COMPOSE_IMAGE LAWANG_COMPOSE_HTTP_PORT LAWANG_VERSION \
	LAWANG_LOG_FORMAT LAWANG_LOG_LEVEL

project=lawang-smoke
image=lawang:smoke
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

# 0. The image's Go is the minor version go.mod names. The Dockerfile takes the newest patch of it
# on purpose (its comment says why); a different minor would build the image with a toolchain the
# tests never ran on.
want=$(sed -n 's/^go \([0-9]*\.[0-9]*\).*/\1/p' "$root/go.mod")
have=$(sed -n 's/^ARG GO_VERSION=\([0-9]*\.[0-9]*\).*/\1/p' "$root/Dockerfile")
[ -n "$want" ] && [ "$have" = "$want" ] ||
	fail "the Dockerfile builds with Go ${have:-?} and go.mod names Go ${want:-?}"
pass "the Dockerfile's Go ($have) is go.mod's minor version"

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
	echo "LAWANG_VERSION=$version"
	echo "LAWANG_COMPOSE_HTTP_PORT=${LAWANG_SMOKE_HTTP_PORT:-18080}"
} >>"$envfile"
pass "gen-env.sh writes an owner-only file and will not overwrite it"

# 3. The stack comes up: Postgres healthy, the migrations applied, serve and the fake API running.
dc up --build --detach --wait --quiet-pull >/dev/null 2>&1 || fail "docker compose up did not come up"
pass "docker compose up: postgres, migrate, serve and fake-clickup"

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
	dc exec -T fake-clickup wget -q -S -O - "$@" 2>&1 || true
}
# serve binds its socket only after the database preflight, and compose reports it up as soon as
# the process runs, so the first probe may find nothing listening yet. Fifteen seconds is plenty.
tries=0
until case $(probe http://serve:8080/healthz) in *"HTTP/1.1 200"*ok*) true ;; *) false ;; esac; do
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

# 8. The fake ClickUp API answers the fixtures and refuses what the real one refuses.
task=/api/v2/task/86a1b2
auth="Authorization: a-token-of-this-check"
case $(probe --header "$auth" "http://fake-clickup:8080$task") in
*"HTTP/1.1 200"*'"id"'*) ;;
*) fail "the fake ClickUp API did not answer the fixture task" ;;
esac
case $(probe --header "$auth" "http://fake-clickup:8080$task/comment") in
*"HTTP/1.1 200"*'"comments"'*) ;;
*) fail "the fake ClickUp API did not answer the fixture comments" ;;
esac
case $(probe "http://fake-clickup:8080$task") in
*"HTTP/1.1 401"*) ;;
*) fail "the fake ClickUp API answered a request with no Authorization header" ;;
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
pass "the fake ClickUp API answers the fixtures and refuses no token (401), another task or a near-miss path (404) and a POST (405)"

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
}
for service in migrate serve fake-clickup; do
	hardened "$service"
done
for service in migrate serve; do
	cu=$(docker inspect --format '{{.Config.User}}' "$(dc ps --all --quiet "$service")")
	[ "$cu" = "65532:65532" ] || fail "the $service container runs as '$cu', not 65532:65532"
done
pass "migrate, serve and fake-clickup run read-only, with no capabilities and no-new-privileges, and migrate and serve as 65532"

echo "smoke: all checks passed"
