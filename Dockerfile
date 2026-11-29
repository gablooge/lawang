# The Lawang image: one static binary on a base with nothing else in it.
#
#   make image                     builds lawang:dev with the version "make build" would stamp
#   docker run --rm lawang:dev version
#
# Two stages. The first compiles with CGO_ENABLED=0, so the binary links no C library and runs on
# a base image that has none. The second is distroless "static", which carries CA certificates,
# /etc/passwd with a "nonroot" user, and no shell, no package manager and no libc: there is
# nothing in it for a compromised process to use, and nothing in it to patch but the binary.
#
# The version is a build argument because the build context deliberately carries no .git (see
# .dockerignore), so "git describe" cannot run in here. The Makefile passes the same VERSION it
# links into "make build"; a build without it reports "dev", which is what appversion says about a
# binary with no release version and no VCS revision.

# The Go toolchain. go.mod's "go 1.27.0" is the oldest Go the module builds with, and its
# "toolchain go1.27.4" is the release everything is built and tested with: CI installs it
# (setup-go reads the toolchain line), a local go command older than it switches to it, and the
# image is built with it too. A patch release carries security fixes and no language change, and
# the image is what ships, so the toolchain line names the newest patch release and this follows
# it. make compose-smoke fails when GO_VERSION is not go.mod's toolchain.
#
# The builder is pinned by digest as well, like the distroless base below: a tag such as
# "1.27.4-alpine" is rebuilt in place whenever Alpine or the image itself changes, and this image
# compiles what ships, so whatever is pushed to the tag would go into the binary. The digest is
# the index digest of golang:${GO_VERSION}-alpine, and the two change together: to move to a newer
# Go, change the toolchain line in go.mod, GO_VERSION here and in deploy/compose/fakes.Dockerfile,
# and the acceptance image in compose.yaml, then take the "Digest:" line of
#   docker buildx imagetools inspect golang:<the new version>-alpine
# for all three. make compose-smoke checks that the digest is that Go.
ARG GO_VERSION=1.27.4

FROM golang:${GO_VERSION}-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS build

WORKDIR /src

# The module download is its own layer, so a change to the code does not download it again.
COPY go.mod go.sum ./
RUN go mod download

COPY cmd ./cmd
COPY internal ./internal
COPY migrations ./migrations

ARG VERSION=
# The same flags as the Makefile's build target. -trimpath keeps the builder's paths out of the
# binary, and -s -w drop the symbol table and the DWARF data, which a release does not need.
RUN CGO_ENABLED=0 go build -trimpath \
      -ldflags "-s -w -X github.com/gablooge/lawang/internal/appversion.Version=${VERSION}" \
      -o /out/lawang ./cmd/lawang

# Pinned by digest, because the ":nonroot" tag has no version and moves whenever distroless
# rebuilds: without the digest two builds of one commit could get different bases, and whatever
# is pushed to the tag would go straight into the image. To move to a newer base:
#   docker buildx imagetools inspect gcr.io/distroless/static-debian12:nonroot
# and replace the digest below with the "Digest:" line it prints (the index, not a platform).
FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab

COPY --from=build /out/lawang /lawang

# The ":nonroot" base already runs as 65532, distroless's "nonroot". It is said again here, as a
# number, so that the image stays non-root if the base tag is ever changed to one that is not,
# and so that a runtime that checks runAsNonRoot (Kubernetes does) can see it without reading
# /etc/passwd. make compose-smoke checks the uid of the image and of the running container.
USER 65532:65532

# serve listens here unless LAWANG_LISTEN_ADDR says otherwise.
EXPOSE 8080

ENTRYPOINT ["/lawang"]
CMD ["serve"]
