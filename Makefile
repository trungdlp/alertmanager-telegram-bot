BINARY  := alertmanager-telegram-bot
PKG     := github.com/trungdlp/alertmanager-telegram-bot
IMAGE   ?= ghcr.io/trungdlp/alertmanager-telegram-bot
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT  ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
DATE    ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
CONFIG  ?= examples/config.minimal.yaml

LDFLAGS := -s -w \
	-X $(PKG)/internal/version.Version=$(VERSION) \
	-X $(PKG)/internal/version.Commit=$(COMMIT) \
	-X $(PKG)/internal/version.Date=$(DATE)

.PHONY: build test test-race lint vuln docker helm-lint check-config run clean

build:
	CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o bin/$(BINARY) ./cmd/$(BINARY)

test:
	go test ./...

test-race:
	go test -race -covermode=atomic -coverprofile=coverage.out ./...

lint:
	golangci-lint run ./...

vuln:
	go run golang.org/x/vuln/cmd/govulncheck@latest ./...

docker:
	docker build --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) --build-arg DATE=$(DATE) \
		-t $(IMAGE):$(VERSION) .

helm-lint:
	helm lint charts/$(BINARY)
	helm template test charts/$(BINARY) > /dev/null
	helm template test charts/$(BINARY) --set serviceMonitor.enabled=true,networkPolicy.enabled=true > /dev/null

# Validates CONFIG; secrets may also come from AMTG_* env vars.
check-config: build
	./bin/$(BINARY) -config $(CONFIG) -check-config

# Runs from AMTG_* env vars (and AMTG_CONFIG if set).
run: build
	./bin/$(BINARY)

clean:
	rm -rf bin dist coverage.out
