# syntax=docker/dockerfile:1

# The stand-in for api.telegram.org of the end-to-end test (e2e/), Alpine
# only like the rest. Built from the repository root.
FROM golang:1.27.4-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
COPY e2e/faketg ./e2e/faketg
RUN CGO_ENABLED=0 go build -trimpath -o /out/faketg ./e2e/faketg

FROM alpine:3.25
COPY --from=build /out/faketg /usr/local/bin/faketg
ENTRYPOINT ["/usr/local/bin/faketg"]
