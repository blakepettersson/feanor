.PHONY: tidy test test-e2e vet run run-http build docker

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

run:
	go run ./cmd/forge -transport stdio

run-http:
	go run ./cmd/forge -transport http -addr :8080

build:
	CGO_ENABLED=0 go build -ldflags "-X main.version=$(VERSION)" -o bin/forge ./cmd/forge

docker:
	docker build --build-arg VERSION=$(VERSION) -t forge:$(VERSION) .
