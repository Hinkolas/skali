# Release image for skalid, used by goreleaser: the binary is prebuilt and
# copied into the build context, so this file only assembles the runtime
# layer. Alpine (not scratch) on purpose: the local bundle's bootstrap user
# Job pipes a generated password into `skalid user create` through a shell.
# Pinned by digest (the multi-arch index); bump the tag and digest together,
# in .github/mirrored-images.txt first. Pulled from our GHCR copy of the
# official image (same digest): anonymous pulls from public registries hit
# the shared runners' IP limits and failed releases.
FROM ghcr.io/hinkolas/mirror/alpine:3.25.1@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e
# Keep the mirrored base, but require the patched Alpine 3.25 packages.
RUN apk add --no-cache ca-certificates \
    'busybox>=1.38.0-r13' 'busybox-binsh>=1.38.0-r13' 'ssl_client>=1.38.0-r13' \
    'libcrypto3>=3.5.10-r0' 'libssl3>=3.5.10-r0' 'zlib>=1.4-r0'
COPY skalid /usr/local/bin/skalid
EXPOSE 7070
ENTRYPOINT ["skalid"]
