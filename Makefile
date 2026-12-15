.PHONY: build run test clean lint check hooks docker tidy

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo "dev")
LDFLAGS := -ldflags "-s -w -X github.com/fusionn/internal/version.Version=$(VERSION)"

# Build binary
build:
	go build $(LDFLAGS) -o fusionn ./cmd/fusionn

# Run locally
run:
	go run ./cmd/fusionn

# Run tests
test:
	go test -v -race ./...
	python3 -B -m unittest discover -s services/word-align -p '*_test.py'
	python3 -B -m unittest discover -s duosubs-service -p '*_test.py'

# Run tests with coverage
test-cover:
	go test -v -race -coverprofile=coverage.out ./...
	go tool cover -html=coverage.out -o coverage.html

# Clean build artifacts
clean:
	rm -f fusionn
	rm -f coverage.out coverage.html

# Run linter
lint:
	golangci-lint run ./...

# Run all CI checks locally (lint, build, Go race tests, word-align Python tests)
check:
	./scripts/ci-check.sh

# Enable tracked git pre-commit hook for this clone (and its worktrees)
hooks:
	git config core.hooksPath .githooks

# Tidy dependencies
tidy:
	go mod tidy

# Docker build
docker:
	docker build --build-arg VERSION=$(VERSION) -t fusionn:$(VERSION) .

# Docker compose commands
docker-run:
	docker compose up -d

docker-logs:
	docker compose logs -f

docker-stop:
	docker compose down

# Install dev tools
tools:
	go install github.com/golangci/golangci-lint/cmd/golangci-lint@latest

# Generate (placeholder for future codegen)
generate:
	go generate ./...

