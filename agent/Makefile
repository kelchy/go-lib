SHELL := /bin/bash

.PHONY:

# this will install binary in ${GOPATH}
${GOPATH}/bin/golangci-lint:
	go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@v2.16.0

lint: ${GOPATH}/bin/golangci-lint
	${GOPATH}/bin/golangci-lint run ./...

test: lint
	go test -coverprofile coverage.out . ./mcp ./convex ./anthropic ./openai ./gemini ./grok ./voice ./openai/voice ./grok/voice ./gemini/voice ./internal/realtime ./text ./fallback
	go tool cover -func=coverage.out
