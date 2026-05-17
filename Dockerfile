# syntax=docker/dockerfile:1.7

# ---------- Stage 1: builder ----------
FROM golang:1.25-alpine AS builder

ARG BIN=server

WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .

ARG TARGETARCH=amd64
RUN CGO_ENABLED=0 GOOS=linux GOARCH=${TARGETARCH} \
    go build \
        -trimpath \
        -ldflags="-s -w" \
        -o /out/app \
        ./cmd/${BIN}

# ---------- Stage 2: runtime ----------
FROM alpine:3.20 AS runtime

ARG BIN=server
LABEL org.opencontainers.image.title="yuno-paygate-${BIN}" \
      org.opencontainers.image.source="https://github.com/alejodeltoro/yuno-paygate"

RUN apk add --no-cache ca-certificates wget

RUN adduser -D -u 65532 -h /app app

WORKDIR /app
COPY --from=builder /out/app /app/app

USER app:app

EXPOSE 8080 9090

ENTRYPOINT ["/app/app"]
