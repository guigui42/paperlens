FROM golang:1.27.3-trixie AS build
ARG TARGETARCH
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY internal/copilotbundle internal/copilotbundle
# The bundler verifies downloads against the release's SHA256SUMS; the
# committed pin also fixes the runtime hashes the binary checks at extraction.
RUN go tool bundler --platform "linux/${TARGETARCH}" --output internal/copilotbundle \
    && diff -u "internal/copilotbundle/pins/linux_${TARGETARCH}.go.pin" "internal/copilotbundle/zcopilot_linux_${TARGETARCH}.go"
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/paperlens ./cmd/paperlens \
    && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/paperlens-bench ./cmd/bench

FROM debian:trixie-slim AS base
ARG TARGETARCH
ARG VERSION=dev
ARG REVISION=unknown
LABEL org.opencontainers.image.title="Paperlens" \
    org.opencontainers.image.description="Search-first Paperless frontend with an isolated Copilot SDK runtime" \
    org.opencontainers.image.source="https://github.com/guigui42/paperlens" \
    org.opencontainers.image.version="${VERSION}" \
    org.opencontainers.image.revision="${REVISION}" \
    io.paperlens.copilot-sdk.version="2.0.16" \
    io.paperlens.copilot-runtime.version="1.0.129"
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates libstdc++6 \
    && rm -rf /var/lib/apt/lists/* \
    && groupadd --gid 10001 paperlens && useradd --uid 10001 --gid 10001 --no-create-home paperlens \
    && mkdir /data /work /runtime && chown 10001:10001 /data /work /runtime
COPY --from=build /out/paperlens /usr/local/bin/paperlens
USER 10001:10001
WORKDIR /work
ENV PAPERLENS_LISTEN=0.0.0.0:8080 \
    HOME=/runtime/home \
    PAPERLENS_STATE_DIR=/data \
    PAPERLENS_RUNTIME_DIR=/runtime/jobs
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=5s --start-period=15s CMD ["paperlens", "health"]
ENTRYPOINT ["paperlens"]

# Measurement-only image for the runtime topology benchmark.
FROM base AS bench
COPY --from=build /out/paperlens-bench /usr/local/bin/paperlens-bench
ENTRYPOINT ["paperlens-bench"]

FROM base AS runtime
