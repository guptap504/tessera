.PHONY: all frontend backend test clean run

BINARY := tessera
VERSION ?= $(shell git describe --tags --abbrev=0 2>/dev/null || echo dev)

# Automatically embed OAUTH_CLIENT_ID and OAUTH_CLIENT_SECRET from .env (if present) into the binary
ifneq (,$(wildcard .env))
  include .env
endif

LDFLAGS := -s -w -X 'main.buildVersion=$(strip $(VERSION))'
ifneq ($(strip $(OAUTH_CLIENT_ID)),)
  LDFLAGS += -X 'main.buildOAuthClientID=$(strip $(OAUTH_CLIENT_ID))'
endif
ifneq ($(strip $(OAUTH_CLIENT_SECRET)),)
  LDFLAGS += -X 'main.buildOAuthClientSecret=$(strip $(OAUTH_CLIENT_SECRET))'
endif

all: frontend backend

frontend:
	cd web && npm install && npm run build

backend:
	@echo "Compiling $(BINARY) single executable..."
	@CGO_ENABLED=0 go build -trimpath -ldflags="$(LDFLAGS)" -o $(BINARY) .

test:
	go test -v ./...

run: all
	./$(BINARY)

clean:
	rm -f $(BINARY)
	rm -rf web/dist
