SHELL := /bin/bash

.PHONY:

# this will install binary in ${GOPATH}
${GOPATH}/bin/golangci-lint:
	go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@latest

lint: ${GOPATH}/bin/golangci-lint
ifndef SUB
	golangci-lint run ./...
	$(MAKE) lint -C anthropic
else
	$(MAKE) lint -C ${SUB}
endif

test: lint
ifndef SUB
	go test -coverprofile coverage.out . ./mcp
	go tool cover -func=coverage.out
	$(MAKE) test -C anthropic
else
	$(MAKE) test -C ${SUB}
endif
