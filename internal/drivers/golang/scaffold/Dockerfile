# syntax=docker/dockerfile:1

# ── Stage 1: Static Go Binary Build ──────────────────────────────────────────
FROM golang:1.27-alpine AS builder
WORKDIR /src

RUN apk add --no-cache ca-certificates tzdata

COPY go.mod go.sum* ./
RUN go mod download

COPY . .

ARG VERSION="dev"
ARG COMMIT_SHA="unknown"
ARG BUILD_TIME="unknown"

RUN CGO_ENABLED=0 GOOS=linux go build \
    -trimpath \
    -ldflags="-s -w -X main.version=${VERSION} -X main.commit=${COMMIT_SHA} -X main.buildTime=${BUILD_TIME}" \
    -o /out/server .

# ── Stage 2: Minimal Non-Root Alpine Runtime (:8080, UID 65532) ──────────────
FROM alpine:3.21
WORKDIR /app

RUN apk add --no-cache ca-certificates tzdata \
    && addgroup -g 65532 -S nonroot \
    && adduser -u 65532 -S nonroot -G nonroot

COPY --chown=65532:65532 --from=builder /out/server /app/server

USER 65532:65532
EXPOSE 8080

# CMD, not ENTRYPOINT, so that DEPLOY_RELEASE_CMD and sidecars can run other commands.
CMD ["/app/server"]
