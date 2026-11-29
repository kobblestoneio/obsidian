# syntax=docker/dockerfile:1
ARG GO_VERSION=1.26
ARG HAPROXY_VERSION=3.2

FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-alpine AS build
WORKDIR /src
COPY go.mod ./
RUN go mod download
COPY . .
ARG TARGETOS TARGETARCH VERSION=dev
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/obsidian ./cmd/obsidian

# End-to-end tests against the same HAProxy as the image: docker build --target e2e .
FROM haproxy:${HAPROXY_VERSION}-alpine AS e2e
USER root
COPY --from=build /usr/local/go /usr/local/go
ENV PATH=/usr/local/go/bin:$PATH CGO_ENABLED=0
WORKDIR /src
COPY --from=build /src .
ARG E2E_RUN=.
RUN haproxy -vv | head -1 && go test -tags e2e -count=1 -v -timeout 5m -run "$E2E_RUN" ./e2e/

FROM haproxy:${HAPROXY_VERSION}-alpine
USER root
RUN mkdir -p /run/obsidian && chown haproxy:haproxy /run/obsidian
USER haproxy
COPY --from=build /out/obsidian /usr/local/bin/obsidian
EXPOSE 25565 8080 8404
# The haproxy base image stops with SIGUSR1; obsidian handles SIGTERM and soft-stops HAProxy itself.
STOPSIGNAL SIGTERM
ENTRYPOINT ["/usr/local/bin/obsidian"]
