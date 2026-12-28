# syntax=docker/dockerfile:1.29.0@sha256:572cebbc2b15e6f84c077742952674889cb63cd5e9b80abdffcbe587b6f19183

# Images, this frontend included, are pinned by tag and digest, as the CI
# actions are by commit. Dependabot proposes the base images' bumps weekly;
# the Go version and this frontend are bumped by hand with their other pins.
# `docker buildx imagetools inspect <image>:<tag>` prints a digest.

# Go cross-compiles, so building for another architecture needs no emulation.
FROM --platform=$BUILDPLATFORM golang:1.27.5-trixie@sha256:9e90ede802d84ae4c908cea5ebd9751386bd5c925d94e51c45b38844341e4e50 AS go
WORKDIR /src
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod \
    GOWORK=off go mod download
COPY api/ api/
COPY cmd/ cmd/
COPY internal/ internal/
COPY pkg/ pkg/
ARG VERSION=dev
ARG TARGETOS TARGETARCH
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    GOWORK=off CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/ ./cmd/git-brokerd ./cmd/git-broker

# git-brokerd runs git to show what a waiting push would change. The client,
# git-broker, comes along to be copied to where it is needed.
FROM alpine:3.25.1@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e
# The upgrade brings fixes that are newer than the pinned image.
RUN apk upgrade --no-cache && apk add --no-cache git
COPY --from=go /out/ /usr/local/bin/
RUN install -d -o 65532 -g 65532 -m 700 /var/lib/git-broker
USER 65532:65532
VOLUME /var/lib/git-broker
EXPOSE 443
ENTRYPOINT ["/usr/local/bin/git-brokerd"]
