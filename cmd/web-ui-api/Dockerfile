# Multi-stage build for web-ui-api

# Stage 1: Build the dashboard.
FROM --platform=$BUILDPLATFORM node:24-alpine AS frontend

WORKDIR /app

COPY web/frontend/package.json web/frontend/package-lock.json ./
RUN npm ci

COPY web/frontend/tsconfig*.json web/frontend/vite.config.ts web/frontend/index.html ./
COPY web/frontend/src/ src/
RUN npm run build

# Stage 2: Build the Go binary with the dashboard embedded (web/frontend/embed.go)
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS builder

WORKDIR /build

COPY go.mod go.sum ./

RUN go mod download

COPY . .
COPY --from=frontend /app/dist web/frontend/dist

# buildx sets TARGETOS/TARGETARCH per platform; cross-compile on $BUILDPLATFORM.
ARG TARGETOS
ARG TARGETARCH
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH go build -ldflags="-w -s" -o web-ui-api ./cmd/web-ui-api

# Stage 3: Runtime
FROM alpine:3.24

# Install ca-certificates for HTTPS
RUN apk --no-cache add ca-certificates

WORKDIR /app

# The SQLite database lives in /data (DATABASE_PATH=/data/ticket-scanner.db):
# mount a volume there. Owned by the runtime user so a fresh named volume,
# which copies this directory's ownership, is writable.
RUN mkdir /data && chown 1000:1000 /data

COPY --from=builder /build/web-ui-api .

# Run as non-root user (defense-in-depth; k8s securityContext also enforces this)
USER 1000:1000

EXPOSE 8080

HEALTHCHECK --interval=30s --timeout=5s --start-period=5s --retries=3 \
    CMD wget --quiet --tries=1 --spider http://localhost:8080/healthz || exit 1

CMD ["./web-ui-api"]
