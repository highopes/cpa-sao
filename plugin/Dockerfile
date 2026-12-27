# The plugin as a tiny image. An init container copies the file into the volume that CPA loads
# plugins from, so that the official CPA image stays unchanged. Build with build-image.sh.
# bookworm on purpose: the plugin must not need a newer glibc than the CPA image has.
FROM golang:1.26-bookworm AS build
ARG GOPROXY=https://proxy.golang.org,direct
ENV CGO_ENABLED=1 GOAMD64=v1 GOTOOLCHAIN=local GOPROXY=${GOPROXY}
WORKDIR /src/plugin
COPY plugin/go.mod plugin/go.sum ./
RUN go mod download
COPY deploy/splunk-ao.yaml /src/deploy/
COPY plugin/*.go ./
RUN go vet . && go test -race -timeout 120s .
ARG VERSION=dev
RUN go build -trimpath -buildmode=c-shared -ldflags "-s -w -X main.version=${VERSION}" -o /out/splunk-ao.so .

FROM busybox:1.37
LABEL org.opencontainers.image.title=cpa-splunk-ao-plugin \
      org.opencontainers.image.source=https://github.com/highopes/cpa-sao
COPY --from=build /out/splunk-ao.so /plugin/splunk-ao.so
USER 10001:10001
