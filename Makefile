GO ?= go
BIN := bin/aier
RUNNER_IMAGE ?= aier-runner:dev

.PHONY: build test vet fmt fmt-check check runner migrate report clean

build:
	$(GO) build -o $(BIN) ./cmd/aier

test:
	$(GO) test -race -count=1 ./...

vet:
	$(GO) vet ./...

fmt:
	gofmt -w cmd internal migrations test

fmt-check:
	@test -z "$$(gofmt -l cmd internal migrations test)" || (echo "unformatted files:"; gofmt -l cmd internal migrations test; exit 1)

check: fmt-check vet test

runner:
	docker build -t $(RUNNER_IMAGE) deploy/runner

migrate: build
	./$(BIN) migrate

report: build
	./$(BIN) report

clean:
	rm -rf bin
