FROM --platform=$BUILDPLATFORM golang:1.24-bookworm AS builder

ARG TARGETOS
ARG TARGETARCH
ARG MPV_REPO=sky8282/mpv-openJOC
ARG MPV_VERSION=latest

WORKDIR /src

RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates \
    curl \
    && rm -rf /var/lib/apt/lists/*

COPY go.mod ./
COPY *.go ./
COPY config.yaml ./

RUN CGO_ENABLED=0 GOOS=${TARGETOS:-linux} GOARCH=${TARGETARCH:-amd64} \
    go build -trimpath -ldflags="-s -w" -o /out/navidrome-spatial-proxy .

RUN set -eux; \
    mkdir -p /out/hrtf; \
    ARCH="${TARGETARCH:-amd64}"; \
    case "${ARCH}" in \
      amd64) MPV_ASSET="mpv-linux-x64.tar.gz" ;; \
      arm64) MPV_ASSET="mpv-linux-arm64.tar.gz" ;; \
      *) echo "unsupported arch: ${ARCH}" >&2; exit 1 ;; \
    esac; \
    if [ "${MPV_VERSION}" = "latest" ]; then \
      ASSET_URL="https://github.com/${MPV_REPO}/releases/latest/download/${MPV_ASSET}"; \
    else \
      ASSET_URL="https://github.com/${MPV_REPO}/releases/download/${MPV_VERSION}/${MPV_ASSET}"; \
    fi; \
    TMPDIR="$(mktemp -d)"; \
    mkdir -p "${TMPDIR}/ext"; \
    curl -fL --retry 3 --retry-delay 2 -o "${TMPDIR}/${MPV_ASSET}" "${ASSET_URL}"; \
    tar -xzf "${TMPDIR}/${MPV_ASSET}" -C "${TMPDIR}/ext"; \
    MPV_BIN="$(find "${TMPDIR}/ext" -type f -name 'mpv' | head -n 1 || true)"; \
    if [ -z "${MPV_BIN}" ]; then \
      echo "mpv binary not found in ${MPV_ASSET}" >&2; \
      find "${TMPDIR}/ext" -maxdepth 3 >&2; \
      exit 1; \
    fi; \
    install -m 0755 "${MPV_BIN}" /out/mpv; \
    find "${TMPDIR}/ext" -type f \( -name '*.jochrtf' -o -name '*.sofa' \) -exec cp {} /out/hrtf/ \; ; \
    rm -rf "${TMPDIR}"

FROM debian:trixie-slim

RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates \
    curl \
    ffmpeg \
    tzdata \
    && rm -rf /var/lib/apt/lists/* \
    && mkdir -p /data /usr/local/bin/hrtf

WORKDIR /data

COPY --from=builder /out/navidrome-spatial-proxy /usr/local/bin/navidrome-spatial-proxy
COPY --from=builder /out/mpv /usr/local/bin/mpv
COPY --from=builder /out/hrtf/ /usr/local/bin/hrtf/

RUN chmod 0755 /usr/local/bin/navidrome-spatial-proxy /usr/local/bin/mpv \
    && (/usr/local/bin/mpv --version >/dev/null || { echo "=== arch: $(uname -m) ==="; ldd /usr/local/bin/mpv || true; exit 1; })

ENV NSP_CONFIG=/data/config.yaml

VOLUME ["/data"]

EXPOSE 4534

HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD curl -fsS http://127.0.0.1:4534/spatial/health || exit 1

ENTRYPOINT ["/usr/local/bin/navidrome-spatial-proxy"]