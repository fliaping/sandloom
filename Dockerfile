ARG BASE_IMAGE=agent-sandbox-base:latest

# Optional LayerFS workspace backend (docs/LAYERFS.md). Built from source at a
# pinned commit, because LayerFS 2.0 publishes no binaries. The daemon must sit
# at <bin dir>/../bundle/linux-<arch>/layerfs-daemon.
FROM rust:1.85-bookworm AS layerfs-builder
ARG LAYERFS_REPOSITORY=https://github.com/Ephemeral-AI-Lab/layerfs
ARG LAYERFS_COMMIT=e581188f7756ead42b17369b010eaa0e7478a91a
RUN apt-get update \
    && apt-get install -y --no-install-recommends pkg-config libssl-dev \
    && rm -rf /var/lib/apt/lists/*
RUN git clone ${LAYERFS_REPOSITORY} /src/layerfs \
    && cd /src/layerfs \
    && git checkout -q ${LAYERFS_COMMIT}
RUN cd /src/layerfs \
    && cargo build --locked --release -p layerfs-cli -p layerfs-daemon \
    && mkdir -p /opt/layerfs/bin /opt/layerfs/bundle/linux-$(uname -m) \
    && cp target/release/layerfs /opt/layerfs/bin/layerfs \
    && cp target/release/layerfs-daemon /opt/layerfs/bundle/linux-$(uname -m)/layerfs-daemon

# Build Sandloom Go binaries (CGO enabled for SQLite + PID-1 userns FUSE constructor).
FROM golang:1.24-bookworm AS go-builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd ./cmd
COPY internal ./internal
COPY pkg ./pkg
RUN CGO_ENABLED=1 go build -trimpath -ldflags="-s -w" -o /out/sandloom ./cmd/sandloom \
    && CGO_ENABLED=1 go build -trimpath -ldflags="-s -w" -o /out/sandloom-doctor ./cmd/sandloom-doctor

FROM ${BASE_IMAGE}

COPY --from=layerfs-builder /opt/layerfs /opt/layerfs
COPY --from=go-builder /out/sandloom /app/sandloom
COPY --from=go-builder /out/sandloom-doctor /app/sandloom-doctor
RUN ln -sf /app/sandloom /usr/local/bin/sandloom \
    && ln -sf /app/sandloom-doctor /usr/local/bin/sandloom-doctor

RUN apt-get update \
    && apt-get install -y --no-install-recommends fuse3 \
    && rm -rf /var/lib/apt/lists/* \
    && test -u /usr/bin/fusermount3

LABEL org.opencontainers.image.title="Sandloom"

WORKDIR /app
ENV SANDBOX_BUBBLEWRAP_PATH=/usr/bin/bwrap \
    SANDBOX_SETPRIV_PATH=/usr/bin/setpriv \
    SANDBOX_PRLIMIT_PATH=/usr/bin/prlimit \
    SANDBOX_LOCAL_ROOT=/var/lib/agent-sandbox/sandboxes

COPY start.sh ./start.sh
RUN chmod 0755 /app/start.sh /app/sandloom /app/sandloom-doctor

VOLUME ["/var/lib/agent-sandbox"]
EXPOSE 8080
HEALTHCHECK --interval=10s --timeout=3s --start-period=10s --retries=3 \
    CMD curl -fsS "http://127.0.0.1:${SANDBOX_PORT:-8080}/healthz" || exit 1

CMD ["/app/start.sh"]
