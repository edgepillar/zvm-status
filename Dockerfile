# syntax=docker/dockerfile:1.7@sha256:a57df69d0ea827fb7266491f2813635de6f17269be881f696fbfdf2d83dda33e
#
# The prober and its API. The status page itself is a static bundle the gateway
# serves (gateway/build-sites.ps1 in the zvm repo builds it); nothing here
# serves HTML, so a page change needs no image rebuild.

FROM golang:1.25-alpine@sha256:1ae0735f00daffa3aaf1363a5184c0d2dc55c78e3db4ec70241cdac97bf84b59 AS build
ENV GOTOOLCHAIN=local GOWORK=off GOTELEMETRY=off GOFLAGS=-mod=readonly
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download && go mod verify
COPY *.go ./
# modernc.org/sqlite is pure Go, so the binary is static and the image needs no
# libc.
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/zvm-status .

FROM alpine:3.22@sha256:49340b346798875b5592e5d420241f2f9cfba5f47e62ebb1446a1b34734e898f
RUN apk add --no-cache ca-certificates wget
COPY --from=build /out/zvm-status /usr/local/bin/zvm-status
# Make a fresh data volume writable by the service, including SQLite sidecars.
RUN addgroup -S -g 10001 status && \
    adduser -S -D -H -u 10001 -G status status && \
    install -d -m 0750 -o 10001 -g 10001 /data
VOLUME /data
WORKDIR /data
USER 10001:10001
ENTRYPOINT ["zvm-status"]
CMD ["-db=/data/status.db"]
