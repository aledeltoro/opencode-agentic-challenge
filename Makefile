.PHONY: run run-mockpsp run-all test loadtest build

## run: Start the payment server (PORT=8080 by default).
run:
	go run ./cmd/server

## run-mockpsp: Start the mock PSP server (MOCK_PSP_PORT=9090 by default).
run-mockpsp:
	go run ./cmd/mockpsp

## run-all: Start both the mock PSP and the payment server.
run-all:
	@echo "Starting mock PSP in background..."
	@go run ./cmd/mockpsp &
	@echo "Starting payment server..."
	@go run ./cmd/server

## test: Run all tests with race detector.
test:
	go test -race ./...

## loadtest: Run the load-test client against a local server.
## Requires: make run-all (or a running server on :8080).
loadtest:
	go run ./cmd/loadtest -url http://localhost:8080 -n 200 -dup 0.1 -burst-ms 5000

## build: Compile all binaries to ./bin/.
build:
	@mkdir -p bin
	go build -o bin/server ./cmd/server
	go build -o bin/mockpsp ./cmd/mockpsp
	go build -o bin/loadtest ./cmd/loadtest
