VERSION ?= 0.5.2

.PHONY: test vet web build build-luna build-native-helper

test: web
	go test ./...

vet: web
	go vet ./...

web:
	cd web && npm ci && npm run build

build: web build-native-helper
	mkdir -p bin
	go build -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o bin/mcpc-terra ./cmd/mcpc-terra
	go build -tags "$(if $(filter darwin,$(shell go env GOOS)),computer_helper,)" -trimpath -ldflags "-s -w -X main.version=$(VERSION)" -o bin/mcpc-luna ./cmd/mcpc-luna

# Native local builds embed the helper automatically. Cross release builds
# require assets produced on macOS (see scripts/build-computer-helper.sh).
build-native-helper:
ifeq ($(shell go env GOOS),darwin)
	MCPC_HELPER_ARCHES="$(shell go env GOARCH)" sh scripts/build-computer-helper.sh
endif

build-luna:
	MCPC_VERSION="$(VERSION)" sh scripts/build-luna.sh
