# ── Stage 1: base ──────────────────────────────────────────────────
ARG VERSION=0.1.5
FROM golang:1.26-bookworm@sha256:dc40a13b61304647ed7e5d581d246b86413dfc29d63c6d018310feb93cd98fc0 AS base
ARG VERSION

# The `curl … | bash -` installers below must fail when curl fails, instead of
# piping an empty script into bash and reporting success.
SHELL ["/bin/bash", "-o", "pipefail", "-c"]

RUN curl -fsSL https://deb.nodesource.com/setup_22.x | bash - \
    && apt-get install -y nodejs \
    && apt-get clean \
    && rm -rf /var/lib/apt/lists/*

RUN go install github.com/air-verse/air@v1.52.3

# Hub user (1000) and the separate unprivileged user plugin processes run as
# (1001). Plugins under a different uid cannot read the hub's 0600 files
# (config.yaml with the hub secrets, doimus.db, pairing-pin.txt).
RUN useradd -m -u 1000 doimus \
    && useradd -M -u 1001 -r -s /usr/sbin/nologin doimus-plugins

WORKDIR /app
RUN mkdir -p tmp

COPY backend/go.mod backend/go.sum ./
# Cache mount: keeps the module cache across builds even when go.sum changes,
# so a dependency bump does not re-download the world.
RUN --mount=type=cache,target=/go/pkg/mod go mod download

# ── Stage 2: Cactus native runtime ─────────────────────────────────
FROM base AS cactus
ARG TARGETARCH
RUN install -d /usr/share/keyrings \
    && curl -fsSL https://apt.llvm.org/llvm-snapshot.gpg.key \
      -o /usr/share/keyrings/apt.llvm.org.asc \
    && echo "deb [signed-by=/usr/share/keyrings/apt.llvm.org.asc] https://apt.llvm.org/bookworm/ llvm-toolchain-bookworm-21 main" \
      > /etc/apt/sources.list.d/llvm.list \
    && apt-get update \
    && apt-get install -y --no-install-recommends libc++-21-dev libc++abi-21-dev \
    && apt-get clean \
    && rm -rf /var/lib/apt/lists/*
RUN set -eu; \
    case "$TARGETARCH" in \
      amd64) platform=linux-x86_64; library_sha=a977d506ed9545369628cfe9fbf87747d73ab766ac376d8c1c098146485327c4 ;; \
      arm64) platform=linux-arm64; library_sha=31ee6ce7b0b1390fc8ffa6d242d2aa3cdae18b405d7d885d483cd79258016dd0 ;; \
      *) echo "Unsupported Cactus target architecture: $TARGETARCH" >&2; exit 1 ;; \
    esac; \
    base_url="https://huggingface.co/Cactus-Compute/cactus/resolve/f4ab2741203a282c6e7b89983de2b5e5b2e805a8/releases/4.1.4"; \
    mkdir -p /opt/cactus/lib; \
    curl -fsSL "$base_url/$platform/libcactus.a" -o /opt/cactus/lib/libcactus.a; \
    curl -fsSL "$base_url/$platform/cactus.h" -o /opt/cactus/lib/cactus.h; \
    curl -fsSL "$base_url/LICENSE" -o /opt/cactus/LICENSE; \
    printf '%s  %s\n' "$library_sha" /opt/cactus/lib/libcactus.a \
      9be7eb25b1d89180495d04a0d2c27053f282dac85add50cacc48d73302819d9d /opt/cactus/lib/cactus.h \
      cfc7749b96f63bd31c3c42b5c471bf756814053e847c10f3eb003417bc523d30 /opt/cactus/LICENSE \
      | sha256sum --check --status

# ── Stage 3: dev ───────────────────────────────────────────────────
FROM cactus AS dev
ENV CGO_ENABLED=1
EXPOSE 8765
CMD ["sh", "-c", "mkdir -p tmp/air && air -c .air.toml"]

# ── Stage 4: builder ───────────────────────────────────────────────
FROM cactus AS builder
COPY backend/ .
# Cache mount: a source-only change should recompile without re-downloading
# every dependency.
RUN --mount=type=cache,target=/go/pkg/mod --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=1 go build -tags needle_cgo \
    -ldflags="-s -w -X github.com/doimus/backend/internal/api.Version=${VERSION}" \
    -o /doimus \
    ./cmd/doimus

# ── Stage 5: prod ──────────────────────────────────────────────────
FROM debian:bookworm-slim@sha256:88200866dfff7ea7f5cbcb6ec7c8a701889efe6fe859fe64d6990e4b07ea4171 AS prod
LABEL org.opencontainers.image.source="https://github.com/doimushome/doimus-core"
ENV DOIMUS_ENV=production

# Not inherited from the base stage — this one is FROM debian, not FROM base.
SHELL ["/bin/bash", "-o", "pipefail", "-c"]

RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates \
    && apt-get clean \
    && rm -rf /var/lib/apt/lists/*

COPY --from=cactus /usr/share/keyrings/apt.llvm.org.asc /usr/share/keyrings/apt.llvm.org.asc
COPY --from=cactus /etc/apt/sources.list.d/llvm.list /etc/apt/sources.list.d/llvm.list

# git is required, not optional: the plugin manager clones a plugin repo on
# install, fetches and hard-resets it on update, and rev-parses commits for the
# rollback path. Without it every one of those failed on a real board.
#
# ffmpeg is deliberately NOT here. It was installed twice (base and prod) and
# pulled 213 shared libraries for ~300 MB on a flash-backed board. The hub
# never execs it — camera transcoding is done by the camera plugins, which run
# as Node subprocesses and resolve their own binaries from npm
# (doimus-tapo-kasa and doimus-tuya via @ffmpeg-installer).
RUN apt-get update \
    && apt-get install -y --no-install-recommends curl git libstdc++6 libc++1 libc++abi1 \
    && curl -fsSL https://deb.nodesource.com/setup_22.x | bash - \
    && apt-get install -y nodejs \
    && apt-get clean \
    && rm -rf /var/lib/apt/lists/* /etc/apt/sources.list.d/llvm.list /usr/share/keyrings/apt.llvm.org.asc

RUN useradd -m -u 1000 doimus \
    && useradd -M -u 1001 -r -s /usr/sbin/nologin doimus-plugins
WORKDIR /home/doimus

COPY --from=builder /doimus /usr/local/bin/doimus
COPY --from=cactus /opt/cactus/LICENSE /usr/share/doc/cactus/LICENSE
COPY LICENSE.md NOTICE /usr/share/doc/doimus/
COPY backend/docker-entrypoint.sh /usr/local/bin/doimus-entrypoint
RUN chmod +x /usr/local/bin/doimus-entrypoint
EXPOSE 8765
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
  CMD ["curl", "-f", "http://localhost:8765/api/v1/system/health"]
# The entrypoint drops the hub to `doimus` and keeps only CAP_SETUID/CAP_SETGID
# so plugin processes can run under `doimus-plugins`.
ENTRYPOINT ["/usr/local/bin/doimus-entrypoint"]
CMD ["doimus"]
