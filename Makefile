.PHONY: build build-linux run test test-db e2e vet lint fmt tidy docker-up docker-down docker-logs

# The build stamps of internal/buildinfo (/about). A local build gets the
# commit, the date and the git user; the release pipeline sets BUILD_NUMBER
# (the CI run) and BUILD_BY (who pushed) too.
PKG          := github.com/Octanium91/home-bot-go/internal/buildinfo
BUILD_COMMIT ?= $(shell git rev-parse HEAD 2>/dev/null)
BUILD_DATE   ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
BUILD_BY     ?= $(shell git config user.name 2>/dev/null)
BUILD_NUMBER ?=
BUILD_REPO   ?= https://github.com/Octanium91/home-bot-go
LDFLAGS      := -s -w -X '$(PKG).Commit=$(BUILD_COMMIT)' -X '$(PKG).Number=$(BUILD_NUMBER)' 	-X '$(PKG).Date=$(BUILD_DATE)' -X '$(PKG).BuiltBy=$(BUILD_BY)' -X '$(PKG).Repository=$(BUILD_REPO)'
# GOARCH of build-linux: 386, amd64 or arm64.
ARCH ?= amd64

build:
	go build -ldflags="$(LDFLAGS)" -o bin/homebot ./cmd/bot

# Static Linux binary of ARCH, the same flags the Dockerfile uses.
build-linux:
	CGO_ENABLED=0 GOOS=linux GOARCH=$(ARCH) go build -trimpath -ldflags="$(LDFLAGS)" -o bin/homebot-linux-$(ARCH) ./cmd/bot

run:
	go run ./cmd/bot

test:
	go test ./...

# PostgreSQL integration tests (skipped unless TEST_DATABASE_URL is set).
# The default DSN targets the compose db published on 127.0.0.1:POSTGRES_HOST_PORT.
test-db:
	TEST_DATABASE_URL=$${TEST_DATABASE_URL:-postgres://homebot:homebot@127.0.0.1:$${POSTGRES_HOST_PORT:-5432}/homebot?sslmode=disable} go test ./internal/repository/postgres/

# The whole stack from scratch in Docker against a stand-in for Telegram
# (e2e/): the set-up, the wizard, a bill, the settings, restarts, the
# database down. A few minutes; E2E_KEEP=1 leaves the stack running.
e2e:
	go test -tags e2e -count=1 -timeout 20m -v ./e2e/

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
