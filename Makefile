.PHONY: dev dev-down tidy test test-e2e vet lint fmt schema run run-http build docker

VERSION ?= dev

tidy:
	go mod tidy
	cd e2e && go mod tidy

test:
	go test ./...

# Needs Docker: Postgres via testcontainers, and the feanor binary driven over MCP.
test-e2e:
	cd e2e && go test -count=1 ./...

vet:
	go vet ./...
	cd e2e && go vet ./...

# Config: .golangci.yml (also found from e2e/, which is a separate module).
lint:
	golangci-lint run ./...
	cd e2e && golangci-lint run ./...

# Regenerate the feanor.yaml JSON Schema after changing templates.Manifest
# (TestSchemaFileIsCurrent fails until you do).
schema:
	go run ./cmd/feanor templates schema > templates/feanor.schema.json.tmp \
		&& mv templates/feanor.schema.json.tmp templates/feanor.schema.json \
		|| { rm -f templates/feanor.schema.json.tmp; exit 1; }

fmt:
	golangci-lint fmt ./...
	cd e2e && golangci-lint fmt ./...

run:
	go run ./cmd/feanor serve

run-http:
	go run ./cmd/feanor serve --transport http

# Local harness, all local processes: an in-memory OCI registry, the Package
# CRD and one Package per bundled template in your local cluster, and feanor
# as a local binary serving MCP at http://127.0.0.1:8090/mcp. See the Tiltfile.
dev:
	tilt up

dev-down:
	tilt down

build:
	CGO_ENABLED=0 go build -ldflags "-X main.version=$(VERSION)" -o bin/feanor ./cmd/feanor

docker:
	docker build --build-arg VERSION=$(VERSION) -t feanor:$(VERSION) .
