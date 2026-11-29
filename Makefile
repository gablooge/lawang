.DEFAULT_GOAL := check

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null)
LDFLAGS := -s -w -X github.com/gablooge/lawang/internal/appversion.Version=$(VERSION)

# sqlc runs from its pinned image, so nobody installs it and CI generates with the same version.
SQLC := docker run --rm -v "$(CURDIR)":/src -w /src sqlc/sqlc:1.31.1

.PHONY: check build test vet lint tidy sqlc sqlc-check tunnel acceptance-live \
	image compose-env compose-up compose-down compose-smoke compose-acceptance

# What CI runs. An item in docs/backlog.md is not done until this is green.
#
# The live checks are deliberately NOT here and NOT in CI: they need real provider credentials,
# which CI does not have and must never have. See "Credentials for live verification" in CLAUDE.md,
# and the acceptance-live target below.
check: tidy sqlc-check vet lint test

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o bin/lawang ./cmd/lawang

test:
	go test -race -count=1 ./...

vet:
	go vet ./...

lint:
	golangci-lint run

# Fails if go.mod or go.sum would change, without changing them.
tidy:
	go mod tidy -diff

# The container image, built the way "make build" builds the binary: CGO_ENABLED=0, the same
# ldflags, and the same VERSION, passed in because the build context carries no .git.
image:
	docker build --build-arg VERSION=$(VERSION) -t lawang:dev .

# The local stack (compose.yaml). compose-env writes .env with fresh passwords and a fresh vault
# key the first time, and leaves an existing one alone, because the database volume was set up
# with it. compose-up builds the image and waits until Postgres is healthy and the migrations have
# run. For serve it waits only until the process is running, not until it listens: serve has no
# healthcheck, because the image has no shell or HTTP client to run one, and it binds after its
# database preflight, so the first request may need a retry. compose-down keeps the volume;
# "docker compose down --volumes" and removing .env start over.
compose-env:
	@if [ -e .env ]; then echo "compose-env: keeping the existing .env"; else sh deploy/compose/gen-env.sh .env; fi

compose-up: compose-env
	LAWANG_VERSION=$(VERSION) docker compose up --build --detach --wait

compose-down:
	docker compose down

# Builds and starts a throwaway copy of the stack under its own project name, ports and secrets,
# checks what B27 promises of it, and removes it again, volume included. It does not touch the
# stack compose-up runs. Like the live checks it is not part of check: it builds an image.
compose-smoke:
	sh deploy/compose/smoke.sh $(VERSION)

# The M1 acceptance suite against a throwaway copy of the stack, the same way: its own project,
# ports and secrets, removed again afterwards. It sets up one tenant with "lawang operator issue",
# "lawang sink" and "lawang connect" inside the stack, then runs internal/acceptance's compose
# suite (build tag compose) in a Go container on the stack's network. Docker is all it needs.
compose-acceptance:
	sh deploy/compose/acceptance.sh $(VERSION)

# Regenerate the typed queries after changing a migration or a queries.sql file.
sqlc:
	$(SQLC) generate

# Fails if the checked-in generated code is stale.
sqlc-check:
	$(SQLC) diff

# The public webhook tunnel, so a provider can reach this machine. It is started on demand and
# never as a service, and the token travels in the env file so that it is never on a command line.
# Cloudflare forwards ONLY ^/ingress/[a-z][a-z0-9_]{0,31}$$ to http://host.docker.internal:8080 and
# answers 404 itself for everything else; do not loosen that rule (CLAUDE.md).
#
# STOP THIS CONTAINER when the live check is done, and deregister every webhook that points at the
# hostname: one nobody deregistered goes on posting deliveries at a developer machine.
tunnel:
	docker run --rm --name lawang-tunnel \
	  --env-file ~/.config/lawang/cloudflare-tunnel.env \
	  cloudflare/cloudflared:2026.9.1 tunnel --no-autoupdate run

# The live half of the M1 acceptance suite: one real ClickUp delivery, signed by ClickUp, through
# the tunnel. It is the only thing that can show that Verify agrees with ClickUp, because a
# committed signature fixture is always one the tests signed themselves.
#
# It needs "make tunnel" running in another terminal, and three things in the environment:
#
#   LAWANG_LIVE_CLICKUP=1               the explicit opt-in
#   LAWANG_LIVE_CLICKUP_TEAM=...        the test workspace (team) id
#   LAWANG_LIVE_CLICKUP_TASK=...        a task in the designated test list
#
# Everything secret stays in LAWANG_CREDENTIALS_DIR (default ~/.config/lawang). A file or a
# variable that is absent is a skip that names it, never a default. One run creates one webhook and
# posts one comment, and removes both. See internal/acceptance/doc.go.
acceptance-live:
	go test -tags live -count=1 -v -timeout 20m -run 'TestLive' ./internal/acceptance/
