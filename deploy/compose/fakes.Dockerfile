# The compose stack's two test doubles, internal/stackfakes: the fake ClickUp and the strict stub
# sink (backlog item B27). It is never the Lawang image and never shipped: compose.yaml builds it
# as lawang-fakes and runs it twice, once per double, with no port published.
#
# Its build context is the repository, like the Lawang image's, with an allow-list of its own
# (fakes.Dockerfile.dockerignore beside this file, which BuildKit reads in place of the root
# .dockerignore): the module, internal/ and migrations/ without tests, and the two ClickUp
# fixtures the fake answers from. The root .dockerignore keeps every testdata directory out of the Lawang image, and
# that stays as it is.

# The same toolchain as the Lawang image, by the same digest (the Dockerfile at the root says why
# this patch release, why the digest, and how to move both).
ARG GO_VERSION=1.27.4

FROM golang:${GO_VERSION}-alpine@sha256:70bd7ddea8b6cbe5d6943cde279d6b67feb10cc924fb9100d1d8757c1575b280 AS build

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY internal ./internal
# internal/sink reaches the migrations through internal/outbox and internal/store.
COPY migrations ./migrations

RUN CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/stackfakes ./internal/stackfakes

# The same distroless base as the Lawang image, by the same digest, so the stack pulls nothing the
# Lawang image does not already need.
FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab

COPY --from=build /out/stackfakes /stackfakes
COPY internal/provider/clickup/testdata/api_task.json internal/provider/clickup/testdata/api_comments.json /fixtures/

USER 65532:65532

ENTRYPOINT ["/stackfakes"]
