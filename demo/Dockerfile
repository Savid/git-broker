# syntax=docker/dockerfile:1.29.0@sha256:572cebbc2b15e6f84c077742952674889cb63cd5e9b80abdffcbe587b6f19183

# One image for the demo's agent, its fake GitHub and its management shell.
# Build git-broker:local first.
FROM golang:1.27.5-trixie@sha256:9e90ede802d84ae4c908cea5ebd9751386bd5c925d94e51c45b38844341e4e50 AS go
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    GOWORK=off go mod download
COPY api/ api/
COPY cmd/ cmd/
COPY internal/ internal/
COPY pkg/ pkg/
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    GOWORK=off CGO_ENABLED=0 go build -o /out/ ./cmd/fake-github

FROM git-broker:local AS broker

FROM alpine:3.25.1@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e
RUN apk upgrade --no-cache && apk add --no-cache ca-certificates curl git git-daemon github-cli jq openssh-keygen openssl
COPY --from=go /out/fake-github /usr/local/bin/
COPY --from=broker /usr/local/bin/git-broker /usr/local/bin/
# gh has no hook for a login, so this wrapper comes first in PATH.
RUN printf '#!/bin/sh\nexec git-broker exec /usr/bin/gh "$@"\n' > /usr/local/bin/gh && chmod +x /usr/local/bin/gh
COPY examples/print-approvals.sh /usr/local/bin/print-approvals
WORKDIR /root
CMD ["sleep", "infinity"]
