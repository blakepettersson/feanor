.PHONY: dev dev-down tidy test test-e2e vet lint fmt schema secret-rules run run-http build release-snapshot docker

VERSION ?= dev

tidy:
	go mod tidy
	cd e2e && go mod tidy
	cd tools && go mod tidy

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

# Refresh the secret rules templates init checks with, from a gitleaks release
# (MIT; its LICENSE is kept beside the rules). Needs curl and Python 3.11+.
GITLEAKS_VERSION ?= v8.30.1
secret-rules:
	curl -fsSL https://raw.githubusercontent.com/gitleaks/gitleaks/$(GITLEAKS_VERSION)/config/gitleaks.toml -o internal/templatise/gitleaks.toml.tmp \
		|| { rm -f internal/templatise/gitleaks.toml.tmp; exit 1; }
	curl -fsSL https://raw.githubusercontent.com/gitleaks/gitleaks/$(GITLEAKS_VERSION)/LICENSE -o internal/templatise/gitleaks.LICENSE.tmp \
		|| { rm -f internal/templatise/gitleaks.toml.tmp internal/templatise/gitleaks.LICENSE.tmp; exit 1; }
	python3 scripts/gitleaks-rules.py $(GITLEAKS_VERSION) internal/templatise/gitleaks.toml.tmp internal/templatise/gitleaks.json.tmp \
		&& mv internal/templatise/gitleaks.json.tmp internal/templatise/gitleaks.json \
		&& mv internal/templatise/gitleaks.LICENSE.tmp internal/templatise/gitleaks.LICENSE \
		&& rm -f internal/templatise/gitleaks.toml.tmp \
		|| { rm -f internal/templatise/gitleaks.toml.tmp internal/templatise/gitleaks.LICENSE.tmp internal/templatise/gitleaks.json.tmp; exit 1; }

fmt:
	golangci-lint fmt ./...
	cd e2e && golangci-lint fmt ./...

# --templates explicitly: with DATABASE_URL exported (Tilt's host mode),
# serve would otherwise read the package list from the database.
run:
	go run ./cmd/feanor serve --templates ./templates

run-http:
	go run ./cmd/feanor serve --transport http --templates ./templates

# Local harness, all local processes: an in-memory OCI registry holding the
# bundled templates, a packages file listing them, and feanor as a local
# binary serving MCP at http://127.0.0.1:8090/mcp. See the Tiltfile.
dev:
	tilt up

dev-down:
	tilt down

build:
	CGO_ENABLED=0 go build -ldflags "-X main.version=$(VERSION)" -o bin/feanor ./cmd/feanor

# goreleaser, at the version tools/go.mod pins. A separate module keeps its
# large dependency tree out of feanor's go.mod; it never reaches the binary.
GORELEASER = go tool -modfile=tools/go.mod goreleaser

# The release build (.goreleaser.yaml) without publishing or signing, into
# dist/: what a v* tag would release. It refuses an existing dist/ (no
# --clean), so remove that yourself first.
release-snapshot:
	$(GORELEASER) release --snapshot --skip=sign

docker:
	docker build --build-arg VERSION=$(VERSION) -t feanor:$(VERSION) .
