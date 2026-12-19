# syntax=docker/dockerfile:1

# ---- Build stage (Alpine only, per project policy) --------------------------
# It runs on the platform of the builder and cross-compiles for the target
# one (TARGETOS / TARGETARCH, set by BuildKit for every platform of a
# multi-platform build: linux/386, linux/amd64, linux/arm64), so Go never
# runs under emulation.
FROM --platform=$BUILDPLATFORM golang:1.27.4-alpine AS build

RUN apk add --no-cache ca-certificates tzdata git

WORKDIR /src

# Cache module downloads separately from source changes.
COPY go.mod go.sum ./
RUN go mod download

COPY . .

# The build stamps of internal/buildinfo (/about): the release pipeline
# passes them, a deploy may; a build without them says it is a local one.
ARG BUILD_COMMIT=
ARG BUILD_NUMBER=
ARG BUILD_DATE=
ARG BUILD_BY=
ARG BUILD_REPO=
ARG TARGETOS=linux
ARG TARGETARCH
RUN pkg=github.com/Octanium91/home-bot-go/internal/buildinfo \
    && CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags="-s -w \
        -X '$pkg.Commit=$BUILD_COMMIT' -X '$pkg.Number=$BUILD_NUMBER' -X '$pkg.Date=$BUILD_DATE' \
        -X '$pkg.BuiltBy=$BUILD_BY' -X '$pkg.Repository=$BUILD_REPO'" \
        -o /out/homebot ./cmd/bot

# ---- Runtime stage (Alpine only) -------------------------------------------
FROM alpine:3.25

# opus-tools is opusdec: it turns the OGG/Opus of a voice message into WAV for
# the speech models of Ollama, which take nothing else (internal/stt); about
# 1.2 MB with its libraries.
RUN apk add --no-cache ca-certificates tzdata opus-tools \
    && adduser -D -H -u 10001 homebot \
    && mkdir /data && chown homebot:homebot /data && chmod 700 /data

COPY --from=build /out/homebot /usr/local/bin/homebot

ARG BUILD_COMMIT=
ARG BUILD_NUMBER=
ARG BUILD_DATE=
LABEL org.opencontainers.image.title="home-bot-go" \
      org.opencontainers.image.source="https://github.com/Octanium91/home-bot-go" \
      org.opencontainers.image.revision="$BUILD_COMMIT" \
      org.opencontainers.image.version="$BUILD_NUMBER" \
      org.opencontainers.image.created="$BUILD_DATE"

# The settings of the bot (settings.json: the database it uses, and what
# /settings -> More -> For technicians changes). A new volume takes the owner of this directory.
VOLUME /data

USER homebot
ENTRYPOINT ["/usr/local/bin/homebot"]
