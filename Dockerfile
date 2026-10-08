# syntax=docker/dockerfile:1

# ---- Build stage (Alpine only, per project policy) --------------------------
FROM golang:1.27.1-alpine AS build

RUN apk add --no-cache ca-certificates tzdata git

WORKDIR /src

# Cache module downloads separately from source changes.
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/homebot ./cmd/bot

# ---- Runtime stage (Alpine only) -------------------------------------------
FROM alpine:3.23

RUN apk add --no-cache ca-certificates tzdata \
    && adduser -D -H -u 10001 homebot \
    && mkdir /data && chown homebot:homebot /data && chmod 700 /data

COPY --from=build /out/homebot /usr/local/bin/homebot

# The settings of the bot (settings.json: the database it uses, and what
# /settings -> Bot changes). A new volume takes the owner of this directory.
VOLUME /data

USER homebot
ENTRYPOINT ["/usr/local/bin/homebot"]
