.PHONY: run run-mockpsp run-all test loadtest build docker-build docker-up docker-down docker-logs docker-loadtest docker-smoke docker-ps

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

# ──────────────────────────────────────────────────────────────────────────────
# Docker Compose targets
# ──────────────────────────────────────────────────────────────────────────────

## docker-build: Build server, mockpsp, and loadtest images via compose.
docker-build:
	docker compose --profile tools build

## docker-up: Build (if needed) and start the stack in the background.
docker-up:
	docker compose up -d --build
	@echo ""
	@echo "Stack is up:"
	@echo "  server:  http://localhost:8080/healthz"
	@echo "  mockpsp: http://localhost:9090/authorize"
	@echo "Follow logs with:  make docker-logs"

## docker-down: Stop and remove containers and networks. Keeps images.
docker-down:
	docker compose down

## docker-logs: Tail logs from all services (Ctrl-C to detach).
docker-logs:
	docker compose logs -f --tail=100

## docker-ps: Show stack status.
docker-ps:
	docker compose ps

## docker-loadtest: Run the loadtest binary inside the compose network.
## Requires: make docker-up
docker-loadtest:
	docker compose --profile tools run --rm loadtest \
		-url http://server:8080 -n 200 -dup 0.1 -burst-ms 5000

## docker-smoke: Run scripts/smoke.sh against the docker-deployed stack.
docker-smoke:
	@echo "Running smoke test against http://localhost:8080 ..."
	@./scripts/smoke.sh
