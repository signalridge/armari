# syntax=docker/dockerfile:1

FROM --platform=$BUILDPLATFORM oven/bun:1 AS web-builder
WORKDIR /src

COPY package.json bun.lock ./
RUN bun install --frozen-lockfile

COPY index.html tsconfig.json vite.config.ts mygo.config.ts ./
COPY src ./src
COPY locales ./locales
RUN bun run typecheck && \
    bunx vite build --base=/ui/ && \
    for f in dist/assets/pdfium-*.wasm; do [ -f "$f" ] && rm -f "$f" && : > "$f.shared"; done && \
    find dist -type f ! -name '*.gz' ! -name '*.shared' -exec gzip -9 -n {} +

FROM --platform=$BUILDPLATFORM golang:1.27 AS go-builder
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=0.1.0
WORKDIR /src

COPY go.mod go.sum ./
RUN go mod download

COPY . .
COPY --from=web-builder /src/dist ./internal/transport/httpapi/webui/dist

RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-$(go env GOARCH)} \
    go build -trimpath -buildvcs=false -ldflags="-s -w -X main.appVersion=${VERSION}" -o /out/armari . && \
    mkdir -p /var/lib/armari-root/data /var/lib/armari-root/library /var/lib/armari-root/.config && \
    chmod 0700 /var/lib/armari-root /var/lib/armari-root/data /var/lib/armari-root/.config && \
    chmod 0750 /var/lib/armari-root/library && \
    chown -R 65532:65532 /var/lib/armari-root

# purego uses dynamic libc/libdl resolution (no cgo, no GTK/WebKit); base-debian12 provides glibc without GUI libs.
FROM gcr.io/distroless/base-debian12:nonroot

COPY --from=go-builder /out/armari /usr/local/bin/armari
COPY --from=go-builder /src/LICENSE /src/NOTICE /src/THIRD_PARTY_NOTICES.md /usr/share/doc/armari/
COPY --from=go-builder --chown=65532:65532 /var/lib/armari-root /var/lib/armari

USER 65532:65532
WORKDIR /var/lib/armari

# Persistent data and attachment library live on a local lockable volume; rootfs
# may be mounted read-only with --tmpfs /tmp.
ENV HOME=/var/lib/armari \
    ARMARI_DATA_DIR=/var/lib/armari/data \
    ARMARI_LIBRARY_DIR=/var/lib/armari/library \
    TMPDIR=/tmp

VOLUME ["/var/lib/armari"]

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
  CMD ["/usr/local/bin/armari", "healthcheck"]

ENTRYPOINT ["/usr/local/bin/armari"]
CMD ["serve"]
