# Build the static UI once; the runtime contains only the Go binary.
FROM node:24-alpine AS studio
WORKDIR /src
COPY studio/package.json studio/package-lock.json ./studio/
RUN npm ci --prefix studio
COPY studio ./studio
COPY scripts/embed-studio.mjs ./scripts/embed-studio.mjs
RUN npm run build --prefix studio && node scripts/embed-studio.mjs

# The skalid control-plane image. Alpine (not scratch) on purpose: the
# local bundle's bootstrap user Job pipes a generated password into
# `skalid user create --password-stdin` through a shell.
FROM golang:1.26.12-alpine AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
COPY --from=studio /src/internal/studio/dist ./internal/studio/dist
ARG VERSION=v0.0.0-dev
RUN CGO_ENABLED=0 go build -ldflags "-X github.com/Hinkolas/skali/internal/version.Version=${VERSION}" -o /skalid ./cmd/skalid

# Pinned by digest (the multi-arch index); bump the tag and digest together.
FROM alpine:3.25.1@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e
# Keep the mirrored base, but require the patched Alpine 3.25 packages.
RUN apk add --no-cache ca-certificates \
    'busybox>=1.38.0-r13' 'busybox-binsh>=1.38.0-r13' 'ssl_client>=1.38.0-r13' \
    'libcrypto3>=3.5.10-r0' 'libssl3>=3.5.10-r0' 'zlib>=1.4-r0'
COPY --from=builder /skalid /usr/local/bin/skalid
EXPOSE 7070
ENTRYPOINT ["skalid"]
