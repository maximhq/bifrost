# --- UI Build Stage: Build the React + Vite frontend ---
  FROM node:26-alpine3.23@sha256:b8c56f4bf34a261b6f580d6b0bc56cee3bd0271208a8457935d47d5778b411cc AS ui-builder
  WORKDIR /app

  # Apply latest alpine security patches before installing packages
  RUN apk upgrade --no-cache

  # Copy UI package files and install dependencies
  COPY ui/package*.json ./
  RUN npm ci

  # Copy UI source code
  COPY ui/ ./

  # Build UI (skip the copy-build step)
  RUN npm run build-enterprise
  # Skip the copy-build step since we'll copy the files in the Go build stage

  # License inventory of the UI packages; the Go build stage merges it into THIRD_PARTY_LICENSES.txt
  RUN node scripts/thirdPartyLicenses.mjs /tmp/third-party-licenses-ui.txt

  # --- Go Build Stage: Compile the Go binary ---
  FROM golang:1.27.5-alpine3.24@sha256:73ccbb50bd7aee45389a12248d61e76f144a841429551fd6208201b535b09868 AS builder
  WORKDIR /app

  # Install dependencies including gcc for CGO and sqlite (with latest security patches)
  RUN apk upgrade --no-cache && \
    apk add --no-cache gcc musl-dev sqlite-dev binutils binutils-gold

  # Set environment for CGO-enabled build (required for go-sqlite3)
  ENV CGO_ENABLED=1 GOOS=linux

  COPY transports/go.mod transports/go.sum ./
  RUN ls
  RUN cat go.mod
  RUN go mod download

  # Copy source code and dependencies
  COPY transports/ ./

  COPY --from=ui-builder /app/out ./bifrost-http/ui

  # Build the binary with CGO enabled and static SQLite linking
  ENV GOWORK=off
  ARG VERSION=unknown
  RUN set -e; \
    if [ "$(go env GOARCH)" = "amd64" ]; then \
      base_cflags="$(go env CGO_CFLAGS)"; \
      base_cxxflags="$(go env CGO_CXXFLAGS)"; \
      export GOAMD64=v1; \
      export CGO_CFLAGS="${base_cflags:+${base_cflags} }-march=x86-64 -mtune=generic -mno-sse3 -mno-ssse3 -mno-sse4.1 -mno-sse4.2 -mno-popcnt -mno-avx -mno-avx2 -mno-bmi -mno-bmi2 -mno-fma -mno-f16c -mno-lzcnt -mno-movbe -mno-sha -mno-gfni -mno-aes -mno-pclmul -mno-adx -mno-rdrnd"; \
      export CGO_CXXFLAGS="${base_cxxflags:+${base_cxxflags} }-march=x86-64 -mtune=generic -mno-sse3 -mno-ssse3 -mno-sse4.1 -mno-sse4.2 -mno-popcnt -mno-avx -mno-avx2 -mno-bmi -mno-bmi2 -mno-fma -mno-f16c -mno-lzcnt -mno-movbe -mno-sha -mno-gfni -mno-aes -mno-pclmul -mno-adx -mno-rdrnd"; \
    fi; \
    go build \
      -ldflags="-w -s -X main.Version=v${VERSION} -extldflags '-static'" \
      -a -trimpath \
      -tags "sqlite_static" \
      -o /app/main \
      ./bifrost-http

  # Verify build succeeded
  RUN test -f /app/main || (echo "Build failed" && exit 1)

  # License inventory of everything linked into the binary; the runtime stage ships it under /licenses
  COPY --from=ui-builder /tmp/third-party-licenses-ui.txt /tmp/third-party-licenses-ui.txt
  RUN LICENSE_BUILD_TAGS=sqlite_static LICENSE_STATIC_LIBC=musl \
    sh ./third-party-licenses.sh ./bifrost-http /app/THIRD_PARTY_LICENSES.txt /tmp/third-party-licenses-ui.txt

  # --- Runtime Stage: Minimal runtime image ---
  FROM alpine:3.23.7@sha256:ff7f0c727dd796aa36787bfcd9a64bf35a6ce72a73451b3359fde849b6703d63
  WORKDIR /app

  # Install runtime dependencies for CGO-enabled binary
  # musl: C standard library (required for CGO binaries)
  # libgcc: GCC runtime library
  # ca-certificates: For HTTPS connections
  RUN apk upgrade --no-cache && \
    apk add --no-cache musl libgcc ca-certificates zlib

  # Create data directory and set up user
  COPY --from=builder /app/main .
  COPY --from=builder /app/docker-entrypoint.sh .

  # Bifrost's license, the notices file and the generated third-party license inventory
  COPY LICENSE THIRD_PARTY_NOTICES.md /licenses/
  COPY --from=builder /app/THIRD_PARTY_LICENSES.txt /licenses/

  # Getting arguments
  ARG ARG_APP_PORT=8080
  ARG ARG_APP_HOST=0.0.0.0
  ARG ARG_LOG_LEVEL=info
  ARG ARG_LOG_STYLE=json
  ARG ARG_APP_DIR=/app/data

  # Environment variables with defaults (can be overridden at runtime)
  ENV APP_PORT=$ARG_APP_PORT \
    APP_HOST=$ARG_APP_HOST \
    LOG_LEVEL=$ARG_LOG_LEVEL \
    LOG_STYLE=$ARG_LOG_STYLE \
    APP_DIR=$ARG_APP_DIR

  # Go runtime performance tuning (override at runtime for your workload)
  # GOGC: GC target percentage. Higher = less frequent GC, more memory usage.
  #       Default: 100. For high-throughput with available memory, try 200-400.
  # GOMEMLIMIT: Soft memory limit for Go runtime. Set to ~90% of container memory limit.
  #             Example: "1800MiB" for a 2GB container, "3600MiB" for 4GB.
  #             When set, Go will be more aggressive about GC as it approaches this limit.
  # Note: GOMAXPROCS is automatically detected from cgroup CPU limits via automaxprocs.
  ENV GOGC="" \
    GOMEMLIMIT=""


  # adduser -D (no -u) on this alpine base assigns the first free UID, which is
  # 1000 on a fresh image — so the numeric USER 1000:0 below resolves to appuser.
  # Guard the group-writable chmod so it never applies when APP_DIR resolves to
  # /app itself (e.g. --build-arg ARG_APP_DIR=/app), which would make the binary
  # group-0-writable.
  RUN mkdir -p "$APP_DIR/logs" && \
    adduser -D -s /bin/sh appuser && \
    chown -R appuser:appuser /app && \
    chown -R appuser:0 "$APP_DIR" && \
    { [ "$APP_DIR" = "/app" ] || chmod -R g=rwX "$APP_DIR"; } && \
    chmod +x /app/docker-entrypoint.sh
  # Numeric USER (uid:gid) so kubelet can verify runAsNonRoot; group 0 grants
  # write access to the group-0-owned data dir under arbitrary OpenShift UIDs.
  USER 1000:0


  # Declare volume for data persistence
  VOLUME ["${APP_DIR}"]
  EXPOSE $APP_PORT

  # Health check for container status monitoring
  # Uses busybox wget (built into alpine) instead of the standalone wget package
  # to avoid CVE-2025-69194; busybox wget supports -q/-O but not --no-verbose/--tries.
  # The entrypoint records the port it listens on (after PORT and --port) in /tmp/bifrost.port; probe that, falling back to PORT then APP_PORT.
  HEALTHCHECK --interval=30s --timeout=10s --start-period=5s --retries=3 \
    CMD wget -q -O /dev/null "http://127.0.0.1:$(cat "${BIFROST_PORT_FILE:-/tmp/bifrost.port}" 2>/dev/null || echo "${PORT:-${APP_PORT}}")/health" || exit 1

  # Use entrypoint script that handles volume permissions and argument processing
  ENTRYPOINT ["/app/docker-entrypoint.sh"]
  CMD ["/app/main"]
