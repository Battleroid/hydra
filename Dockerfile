# Runtime image: the hydra binary plus ffmpeg and yt-dlp.
FROM golang:1.27.4-alpine3.24 AS build
WORKDIR /src
ENV CGO_ENABLED=0 GOFLAGS=-buildvcs=false
COPY go.mod go.sum* ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY . .
ARG VERSION=dev
RUN --mount=type=cache,target=/root/.cache/go-build --mount=type=cache,target=/go/pkg/mod \
    go build -trimpath -ldflags "-s -w -X main.version=${VERSION}" -o /out/hydra ./cmd/hydra

# yt-dlp: the official standalone musllinux build (a PyInstaller bundle that
# runs on Alpine without Python), pinned by version and sha256. Alpine's own
# package lags the releases and extractor fixes ship often, so it is not used.
# To bump: set YTDLP_VERSION and both hashes from the release's SHA2-256SUMS.
FROM alpine:3.25.0 AS ytdlp
ARG TARGETARCH
ARG YTDLP_VERSION=2026.11.23
ARG YTDLP_SHA256_AMD64=2c8e854c85f713bee8fa654ba40f39952f0885d9581b90fe7c911ffa56ee2366
ARG YTDLP_SHA256_ARM64=af5ea01471dc4ba7df0093ab089c27c156fc2ee9d0210e2bb3a498c13b44f16b
RUN apk add --no-cache ca-certificates wget \
 && case "$TARGETARCH" in \
      amd64) asset=yt-dlp_musllinux; sum=$YTDLP_SHA256_AMD64 ;; \
      arm64) asset=yt-dlp_musllinux_aarch64; sum=$YTDLP_SHA256_ARM64 ;; \
      *) echo "unsupported TARGETARCH: $TARGETARCH" >&2; exit 1 ;; \
    esac \
 && wget -q -O /yt-dlp "https://github.com/yt-dlp/yt-dlp/releases/download/${YTDLP_VERSION}/${asset}" \
 && echo "${sum}  /yt-dlp" | sha256sum -c - \
 && chmod 0755 /yt-dlp

FROM alpine:3.25.0
RUN apk add --no-cache ffmpeg ca-certificates tzdata \
 && addgroup -S -g 10001 hydra && adduser -S -D -H -u 10001 -G hydra hydra \
 && mkdir -p /downloads /data /config && chown 10001:10001 /downloads /data /config
COPY --from=ytdlp /yt-dlp /usr/local/bin/yt-dlp
COPY --from=build /out/hydra /usr/local/bin/hydra
ENV HYDRA_LIBRARY=/downloads HYDRA_DATA=/data HYDRA_CONFIG=/config
USER 10001:10001
EXPOSE 8080
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s CMD ["hydra", "healthcheck"]
ENTRYPOINT ["hydra"]
CMD ["serve"]
