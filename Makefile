.PHONY: tidy test test-e2e vet lint fmt schema run run-http build docker

VERSION ?= dev

tidy:
	go mod tidy
	cd e2e && go mod tidy

test:
	go test ./...

# Needs Docker: Postgres via testcontainers, and the forge binary driven over MCP.
test-e2e:
	cd e2e && go test -count=1 ./...

vet:
	go vet ./...
	cd e2e && go vet ./...

# Config: .golangci.yml (also found from e2e/, which is a separate module).
lint:
	golangci-lint run ./...
	cd e2e && golangci-lint run ./...

# Regenerate the forge.yaml JSON Schema after changing templates.Manifest
# (TestSchemaFileIsCurrent fails until you do).
schema:
	go run ./cmd/forge templates schema > templates/forge.schema.json.tmp \
		&& mv templates/forge.schema.json.tmp templates/forge.schema.json \
		|| { rm -f templates/forge.schema.json.tmp; exit 1; }

fmt:
	golangci-lint fmt ./...
	cd e2e && golangci-lint fmt ./...

run:
	go run ./cmd/forge serve

run-http:
	go run ./cmd/forge serve --transport http

build:
	CGO_ENABLED=0 go build -ldflags "-X main.version=$(VERSION)" -o bin/forge ./cmd/forge

docker:
	docker build --build-arg VERSION=$(VERSION) -t forge:$(VERSION) .
