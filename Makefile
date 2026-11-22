.PHONY: tidy test vet run run-http build docker

VERSION ?= dev

tidy:
	go mod tidy

test:
	go test ./...

vet:
	go vet ./...

run:
	go run ./cmd/forge -transport stdio

run-http:
	go run ./cmd/forge -transport http -addr :8080

build:
	CGO_ENABLED=0 go build -ldflags "-X main.version=$(VERSION)" -o bin/forge ./cmd/forge

docker:
	docker build --build-arg VERSION=$(VERSION) -t forge:$(VERSION) .
