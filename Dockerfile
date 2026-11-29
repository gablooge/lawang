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

# The Go toolchain. go.mod's "go 1.26.0" is the oldest Go the module builds with, and what CI
# tests on (setup-go reads go-version-file). The image is built with the newest patch release of
# that same minor version on purpose: a patch release carries security fixes and no language
# change, and the image is what ships. The minor version has to match go.mod's, and
# make compose-smoke fails when it does not, so raising one without the other is caught.
ARG GO_VERSION=1.26.11

FROM golang:${GO_VERSION}-alpine AS build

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
