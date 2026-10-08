VERSION ?= 0.4.5

.PHONY: test vet web build build-luna

test:
	go test ./...

vet:
	go vet ./...

web:
	cd web && npm ci && npm run build

build: web
	mkdir -p bin
	go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o bin/mcpc-terra ./cmd/mcpc-terra
	go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o bin/mcpc-luna ./cmd/mcpc-luna

build-luna:
	mkdir -p artifacts/luna
	GOOS=darwin GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o artifacts/luna/mcpc-luna-darwin-amd64 ./cmd/mcpc-luna
	GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o artifacts/luna/mcpc-luna-darwin-arm64 ./cmd/mcpc-luna
	GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o artifacts/luna/mcpc-luna-linux-amd64 ./cmd/mcpc-luna
	GOOS=linux GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o artifacts/luna/mcpc-luna-linux-arm64 ./cmd/mcpc-luna
	GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o artifacts/luna/mcpc-luna-windows-amd64.exe ./cmd/mcpc-luna
	GOOS=windows GOARCH=arm64 CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o artifacts/luna/mcpc-luna-windows-arm64.exe ./cmd/mcpc-luna
	if command -v sha256sum >/dev/null 2>&1; then (cd artifacts/luna && sha256sum mcpc-luna-* > SHA256SUMS); else (cd artifacts/luna && shasum -a 256 mcpc-luna-* > SHA256SUMS); fi
