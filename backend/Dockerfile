# syntax=docker/dockerfile:1

# --- build --------------------------------------------------------------------
FROM golang:1.26-alpine AS build
WORKDIR /src

# Dependencies first, so editing code does not re-download modules.
COPY go.mod go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download

COPY . .
ARG VERSION=dev
ARG COMMIT=""
# Static binaries (no cgo), stripped, with reproducible paths.
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 go build -trimpath \
      -ldflags "-s -w -X github.com/akshatdalakoti-stack/switchyard/internal/buildinfo.Version=${VERSION} -X github.com/akshatdalakoti-stack/switchyard/internal/buildinfo.Commit=${COMMIT}" \
      -o /out/api ./cmd/api && \
    CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o /out/seed ./cmd/seed

# --- runtime ------------------------------------------------------------------
# Distroless: no shell, no package manager, runs as an unprivileged user.
# Migrations and the OpenAPI spec are embedded in the binary.
FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/api /out/seed /usr/local/bin/
USER nonroot:nonroot
ENV APP_ENV=production \
    HTTP_ADDR=:8080 \
    METRICS_ADDR=:9091
EXPOSE 8080 9091
# The binary probes its own liveness endpoint (there is no curl here).
HEALTHCHECK --interval=10s --timeout=4s --start-period=20s --retries=3 \
  CMD ["/usr/local/bin/api", "healthcheck"]
# Exec form: the API is PID 1 and receives SIGTERM directly from `docker stop`.
ENTRYPOINT ["/usr/local/bin/api"]
CMD ["serve"]
