# Go binary, rmapi, uv with pinned rmscene/build123d, and poppler. State lives in /data.
#   docker build --build-arg WITH_CAD=false .   # ~1 GB smaller; build123d fetched on first use

ARG GO_VERSION=1.27
ARG UV_VERSION=0.13.10

FROM golang:${GO_VERSION}-trixie AS build
# CI passes the tag (or branch) name.
ARG VERSION=""
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" -o /out/paperloop ./cmd/paperloop

FROM ghcr.io/astral-sh/uv:${UV_VERSION} AS uv

FROM debian:trixie-slim
ARG TARGETARCH
ARG RMAPI_VERSION=v0.0.35
ARG RMAPI_SHA256_amd64=117616151d11937446ead6972b0934f97155443087f8406141db38fd1ac8fb25
ARG RMAPI_SHA256_arm64=645c170d8119b4dcb652cf79612e362fcb032dc0e5869ff520eec1324da39637
ARG WITH_CAD=true

RUN apt-get update && apt-get install -y --no-install-recommends \
        ca-certificates curl tzdata poppler-utils librsvg2-bin \
        libgl1 libglib2.0-0 libxrender1 libxext6 libsm6 libfontconfig1 \
    && rm -rf /var/lib/apt/lists/*

# rmapi (github.com/ddvk/rmapi), checksum-pinned.
RUN set -eu; arch="${TARGETARCH:-amd64}"; \
    case "$arch" in amd64) sum="$RMAPI_SHA256_amd64";; arm64) sum="$RMAPI_SHA256_arm64";; *) echo "no rmapi build for $arch" >&2; exit 1;; esac; \
    curl -fsSL -o /tmp/rmapi.tgz "https://github.com/ddvk/rmapi/releases/download/${RMAPI_VERSION}/rmapi-linux-${arch}.tar.gz"; \
    echo "$sum  /tmp/rmapi.tgz" | sha256sum -c -; \
    tar -xzf /tmp/rmapi.tgz -C /usr/local/bin rmapi; rm /tmp/rmapi.tgz; rmapi version >/dev/null 2>&1 || true

COPY --from=uv /uv /uvx /usr/local/bin/

# Warm the uv cache now, writable by any uid, so the first run downloads nothing.
ENV UV_CACHE_DIR=/opt/uv/cache \
    UV_PYTHON_INSTALL_DIR=/opt/uv/python \
    UV_NO_PROGRESS=1
COPY scripts/render_rm.py /opt/paperloop/scripts/render_rm.py
COPY internal/render/render.go internal/cad/cad.go /tmp/pins/
RUN set -eu; \
    pin() { sed -n "s/.*$1 *= *\"\([^\"]*\)\".*/\1/p" "$2" | head -1; }; \
    rmscene=$(pin RmsceneVersion /tmp/pins/render.go); pillow=$(pin PillowVersion /tmp/pins/render.go); \
    py=$(pin DefaultPython /tmp/pins/cad.go); b3d=$(pin DefaultBuild123d /tmp/pins/cad.go); \
    uv python install "$py"; \
    uv run --no-project --quiet --with "rmscene==$rmscene" --with "pillow==$pillow" python -I -c "import rmscene, PIL"; \
    if [ "$WITH_CAD" = "true" ]; then \
      uv run --no-project --quiet --python "$py" --with "build123d==$b3d" python -I -c "import build123d"; \
    fi; \
    rm -rf /tmp/pins; chmod -R a+rwX /opt/uv

COPY --from=build /out/paperloop /usr/local/bin/paperloop
COPY deploy/docker/paperloop.toml /opt/paperloop/paperloop.docker.toml
COPY deploy/docker/entrypoint.sh /usr/local/bin/paperloop-entrypoint
COPY paperloop.example.toml /opt/paperloop/

ENV PAPERLOOP_CONFIG=/data/config/paperloop.toml \
    PAPERLOOP_SCRIPTS=/opt/paperloop/scripts \
    PAPERLOOP_SERVER_LISTEN=0.0.0.0:8793 \
    RMAPI_CONFIG=/data/config/rmapi.conf \
    HOME=/data/home \
    TZ=UTC

# Not root even under plain `docker run`; compose sets PUID:PGID.
RUN mkdir -p /data && chown 1000:1000 /data
USER 1000:1000
VOLUME /data
EXPOSE 8793
HEALTHCHECK --interval=1m --timeout=5s --start-period=30s \
    CMD curl -fsS http://127.0.0.1:8793/api/status >/dev/null || exit 1
ENTRYPOINT ["paperloop-entrypoint"]
CMD ["paperloop", "watch"]
