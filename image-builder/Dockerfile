FROM debian:bookworm-slim@sha256:88200866dfff7ea7f5cbcb6ec7c8a701889efe6fe859fe64d6990e4b07ea4171

RUN apt-get update && apt-get install -y --no-install-recommends \
    qemu-user-static \
    parted \
    dosfstools \
    e2fsprogs \
    util-linux \
    rsync \
    wget \
    ca-certificates \
    xz-utils \
    zstd \
    kpartx \
    python3 \
    gcc-aarch64-linux-gnu \
    libc6-dev-arm64-cross \
    && rm -rf /var/lib/apt/lists/*

COPY files/ /builder/files/
COPY build.sh /builder/build.sh
RUN chmod +x /builder/build.sh

WORKDIR /builder
ENTRYPOINT ["/builder/build.sh"]
