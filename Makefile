.PHONY: build build-linux run test test-db vet lint fmt tidy docker-up docker-down docker-logs

build:
	go build -o bin/homebot ./cmd/bot

# Static Linux binary, the same flags the Dockerfile uses.
build-linux:
	CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o bin/homebot-linux ./cmd/bot

run:
	go run ./cmd/bot

test:
	go test ./...

# PostgreSQL integration tests (skipped unless TEST_DATABASE_URL is set).
# The default DSN targets the compose db published on 127.0.0.1:POSTGRES_HOST_PORT.
test-db:
	TEST_DATABASE_URL=$${TEST_DATABASE_URL:-postgres://homebot:homebot@127.0.0.1:$${POSTGRES_HOST_PORT:-5432}/homebot?sslmode=disable} go test ./internal/repository/postgres/

vet:
	go vet ./...

fmt:
	gofmt -l -w .

# gofmt must print nothing, then vet.
lint:
	@test -z "$$(gofmt -l .)" || (gofmt -l . && echo "gofmt: files need formatting" && exit 1)
	go vet ./...

tidy:
	go mod tidy

docker-up:
	docker compose up -d --build

docker-down:
	docker compose down

docker-logs:
	docker compose logs -f bot
