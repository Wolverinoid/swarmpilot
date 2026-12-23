GOLANGCI_VERSION := v2.16.0
LINT := bin/golangci-lint-$(GOLANGCI_VERSION)

.PHONY: check build test lint stand-up stand-down parity e2e

check: build test lint

build:
	CGO_ENABLED=0 go build -trimpath -o bin/ ./cmd/...

test:
	go test ./...

lint: $(LINT)
	$(LINT) run ./...

$(LINT):
	GOBIN=$(CURDIR)/bin go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_VERSION)
	mv bin/golangci-lint $(LINT)

stand-up:
	deploy/stand/up.sh

stand-down:
	docker compose -f deploy/stand/compose.yml down -v

parity:
	test/parity.sh

e2e:
	test/e2e.sh
