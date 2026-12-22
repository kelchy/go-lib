SHELL := /bin/bash

.PHONY:

DIR = log redis http convex mcp agent otel schedule cache messaging

test-%:
	$(MAKE) GOPATH=$${PWD} test -C $* SUB=${SUB}

test:
	@for f in ${DIR}; do $(MAKE) test-$${f}; done
