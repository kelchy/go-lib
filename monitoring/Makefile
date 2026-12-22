SHELL := /bin/bash

.PHONY: lint test

lint:
	go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.16.0 run ./...

test: lint
	go vet ./...
	go test -race -coverprofile=coverage.out ./...
	go tool cover -func=coverage.out
