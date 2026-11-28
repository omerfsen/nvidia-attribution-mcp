# The MCP server as one static binary on distroless: no shell, no package manager, no libc,
# user 65532. Bases are pinned by their multi-arch index digests and Go modules by go.sum. The
# builder runs on the build platform and cross-compiles, so a multi-platform build never runs
# the Go toolchain under emulation. Run it with deploy/mcp.sh, the permission manifest: in the
# Service's network namespace, read-only, no capabilities, the log root mounted read-only.
FROM --platform=$BUILDPLATFORM golang:1.27.4-trixie@sha256:430985542100b871e108ccc00e8dcc5eef08ca14ee5825e98ebf563d8ffec4ee AS build
ARG TARGETOS
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum version.txt ./
RUN GOTOOLCHAIN=local GOFLAGS=-mod=readonly go mod download
COPY cmd ./cmd
COPY pkg ./pkg
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH GOTOOLCHAIN=local GOFLAGS=-mod=readonly go build -trimpath \
      -ldflags "-s -w -X main.version=$(cat version.txt)" \
      -o /nvidia-attribution-mcp ./cmd/nvidia-attribution-mcp

FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5
COPY --chmod=555 --from=build /nvidia-attribution-mcp /nvidia-attribution-mcp
LABEL io.modelcontextprotocol.server.name="io.github.omerfsen/nvidia-attribution-mcp"
ENV ATTRIBUTION_MCP_LOG_ROOT=/logs
USER 65532:65532
ENTRYPOINT ["/nvidia-attribution-mcp"]
