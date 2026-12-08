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
ARG MCPC_VERSION=0.6.0
# The macOS CI job places signed native helpers in internal/computer/native/bin
# before this Linux cross-build. The script fails explicitly if they are absent.
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${MCPC_VERSION}" -o /out/mcpc-terra ./cmd/mcpc-terra && \
    MCPC_LUNA_DIR=/out/luna sh scripts/build-luna.sh

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends wget ca-certificates && rm -rf /var/lib/apt/lists/* && useradd --create-home --uid 10001 mcpc && mkdir -p /data /opt/mcpc/luna && chown -R mcpc:mcpc /data /opt/mcpc
COPY --from=build /out/mcpc-terra /usr/local/bin/mcpc-terra
COPY --from=build /out/luna /opt/mcpc/luna
USER mcpc
EXPOSE 8080
ENV MCPC_LISTEN_ADDR=:8080 MCPC_DATA_PATH=/data/mcpc.db MCPC_LUNA_ARTIFACT_DIR=/opt/mcpc/luna
ENTRYPOINT ["/usr/local/bin/mcpc-terra"]
