FROM node:20-bookworm-slim AS web
WORKDIR /src/web
COPY web/package.json web/package-lock.json ./
RUN npm ci
COPY web/ ./
RUN npm run build

FROM golang:1.26 AS build
WORKDIR /src
COPY go.mod go.sum ./
COPY third_party/coder-websocket/go.mod third_party/coder-websocket/go.mod
COPY third_party/coder-websocket/websocket.go third_party/coder-websocket/websocket.go
RUN go mod download
COPY . .
COPY --from=web /src/cmd/mcpc-terra/webdist ./cmd/mcpc-terra/webdist
ARG MCPC_VERSION=0.4.5
RUN mkdir -p /out/luna && \
    CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${MCPC_VERSION}" -o /out/mcpc-terra ./cmd/mcpc-terra && \
    for target in darwin-amd64 darwin-arm64 linux-amd64 linux-arm64 windows-amd64 windows-arm64; do \
      os=${target%-*}; arch=${target#*-}; suffix=""; [ "$os" != "windows" ] || suffix=".exe"; \
      GOOS=$os GOARCH=$arch CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${MCPC_VERSION}" -o /out/luna/mcpc-luna-$os-$arch$suffix ./cmd/mcpc-luna; \
    done && (cd /out/luna && sha256sum mcpc-luna-* > SHA256SUMS)

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends wget ca-certificates && rm -rf /var/lib/apt/lists/* && useradd --create-home --uid 10001 mcpc && mkdir -p /data /opt/mcpc/luna && chown -R mcpc:mcpc /data /opt/mcpc
COPY --from=build /out/mcpc-terra /usr/local/bin/mcpc-terra
COPY --from=build /out/luna /opt/mcpc/luna
USER mcpc
EXPOSE 8080
ENV MCPC_LISTEN_ADDR=:8080 MCPC_DATA_PATH=/data/mcpc.db MCPC_LUNA_ARTIFACT_DIR=/opt/mcpc/luna
ENTRYPOINT ["/usr/local/bin/mcpc-terra"]
