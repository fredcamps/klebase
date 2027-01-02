.PHONY: all deps fmt vet test race cover lint generate

# Keep in step with golangci-lint-action's version in .github/workflows/ci.yml.
GOLANGCI_LINT_VERSION := v2.16.0
BUF := go run github.com/bufbuild/buf/cmd/buf@v1.76.0
# Where go install puts binaries: GOBIN, or GOPATH/bin when GOBIN is unset. Calling
# the tool by path works without a PATH entry or an asdf shim.
GOBIN := $(or $(shell go env GOBIN),$(shell go env GOPATH)/bin)
GOLANGCI_LINT := $(GOBIN)/golangci-lint

all: fmt vet test

deps:
	go mod download
	cd bff && go mod download
	go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)

fmt:
	gofmt -l -w .

vet:
	go vet ./...

test:
	go test ./...

race:
	go test -race ./...

cover:
	go test -coverprofile=coverage.out ./...
	go tool cover -func=coverage.out | tail -1

lint:
	$(GOLANGCI_LINT) run ./...

# Writes gen/ from proto/. Commit the result.
generate:
	$(BUF) lint
	$(BUF) generate
