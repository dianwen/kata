ARG ALPINE_VERSION=3.21
FROM alpine:${ALPINE_VERSION}
# e2fsprogs       -> mke2fs -d (populate ext4 from a directory, no loop device)
# nodejs/npm      -> install Claude Code into the rootfs (builder == target platform)
# openssl         -> password hashing
RUN apk add --no-cache \
    bash curl wget xz tar coreutils \
    e2fsprogs e2fsprogs-extra util-linux \
    nodejs npm openssl
