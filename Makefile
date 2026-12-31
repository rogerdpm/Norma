.PHONY: build test test-race test-contracts vet lint sec vuln check-all run-dev docker-build release-check release-snapshot clean

BINARY := norma
PORT ?= 8004
WORKSPACE_ROOT ?= /tmp/harness-ws-norma

build:
	go build -trimpath -o bin/$(BINARY) ./cmd/norma
	go build -trimpath -o bin/agentcore ./cmd/agentcore

test:
	go test -count=1 ./...

test-race:
	go test -race -count=1 ./contracts/... ./observability/... ./sandbox/... ./a2ui/... ./gitops/... ./mcp/... ./agui/... ./runtime/... ./server/... ./permission/... ./harness/... ./hook/... ./llm/... ./tool/...

test-contracts:
	go test -race -v ./server/... ./agui/... ./a2ui/... ./gitops/... ./sandbox/... ./observability/... ./mcp/...

vet:
	go vet ./...

lint:
	golangci-lint run ./...

sec:
	gosec -conf .gosec.json -severity high -confidence medium ./contracts/... ./observability/... ./sandbox/... ./a2ui/... ./gitops/... ./agui/... ./runtime/... ./server/... ./cmd/norma/... ./mcp/...

sec-all:
	gosec -conf .gosec.json ./...

vuln:
	govulncheck ./...

check-all: vet test-contracts sec vuln release-check

# Local dev server with test identity enabled (matches agent_harnesses make run-*-dev).
run-dev:
	mkdir -p $(WORKSPACE_ROOT)
	HARNESS_ENVIRONMENT=test \
	HARNESS_TEST_IDENTITY_ENABLED=true \
	HARNESS_PROVIDER=$${HARNESS_PROVIDER:-ollama} \
	HARNESS_MODEL=$${HARNESS_MODEL:?set HARNESS_MODEL to a model your provider serves} \
	HARNESS_WORKSPACE_ROOT=$(WORKSPACE_ROOT) \
	HARNESS_PORT=$(PORT) \
	go run ./cmd/norma serve --seed-fixtures

docker-build:
	docker build -t agent-harness-norma:local .

release-check:
	goreleaser check

release-snapshot:
	goreleaser release --snapshot --clean

clean:
	rm -rf bin/ dist/
