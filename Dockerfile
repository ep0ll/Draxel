# syntax=docker/dockerfile:latest

ARG GO_IMAGE=golang:alpine

FROM --platform=$BUILDPLATFORM ${GO_IMAGE} AS build
RUN apk add --no-cache git
WORKDIR /src
COPY go.mod go.sum ./
COPY . .
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
ARG REVISION=unknown
RUN --mount=type=cache,target=/root/.cache/go-build \
    --mount=type=cache,target=/go/pkg/mod \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -mod=vendor -trimpath \
    -ldflags "-s -w -X github.com/draxel/draxel/version.Version=${VERSION} -X github.com/draxel/draxel/version.Revision=${REVISION}" \
    -o /out/draxel ./cmd/draxel

FROM scratch AS release
LABEL moby.buildkit.frontend.network.none="true"
LABEL moby.buildkit.frontend.caps="moby.buildkit.frontend.inputs,moby.buildkit.frontend.subrequests,moby.buildkit.frontend.contexts"
COPY --from=build /out/draxel /bin/draxel
ENTRYPOINT ["/bin/draxel"]
