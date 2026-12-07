# v0.1.4 dependency review — 2026-12-07

Review of what v0.1.4 ships and builds with, at
`0e644d24daad60767af11d17cc35a2d29c7f3bb7` (main after #305), plus the
PostgreSQL images #306 moves to. Like the
[v0.1.3 review](dependency-review-v0.1.3.md), this is an advisory
inventory with a disposition for every high or critical finding, not a
claim that nothing is exploitable.

## Result

- **PostgreSQL is the one finding that changes the release.** The 17.11
  pool image carries 34 high-severity advisories in the PostgreSQL server
  itself, most of them code execution or privilege escalation by an
  authenticated SQL user. On a shared pool, that user can be another
  project's application. #306 moves pools to 17.12 and 18.7 before v0.1.4,
  which clears every server advisory (see
  [PostgreSQL](#postgresql)).
- **Every inventoried image scanned on both Linux architectures:** 29
  images, 58 scans, no failed pulls and no platform mismatches. Most
  findings are Go standard library and `golang.org/x/*` advisories in
  upstream binaries, as in v0.1.3.
- **skalid** carries seven high findings from its Alpine base (BusyBox and
  OpenSSL) that it never reaches. Its binary has no reachable Go advisory.
- **Go source:** govulncheck finds no vulnerable symbol called from Skali
  or the example modules.
- **npm:** the Studio and website audits report zero findings after #305.
- **Deferred to the next round, with reasons below:** a k3s bump (pion/dtls
  criticals persist in the newest k3s), SeaweedFS 4.56, and the chi and
  OpenTelemetry module updates Dependabot reports.

The machine-readable [review evidence](dependency-review-v0.1.4.json)
records input-file hashes, the Trivy database, every scan's digests,
counts and report hash, and the extra local scans. Raw reports are kept
locally under `.cache/dependency-audit/2026-12-07/` and in the
[audit run](https://github.com/Hinkolas/skali/actions/runs/47819928351)'s
artifacts for 30 days.

## Inputs and coverage

- `audit.yml` with `images=true` on `0e644d2`: Trivy 0.76.1, database
  updated 2026-12-07 07:04 UTC. It scans the runtime, build and example
  images `scripts/audit-images.go` derives from the repository on
  `linux/amd64` and `linux/arm64`.
- Local scans with the same Trivy and database:
  - `ghcr.io/hinkolas/skalid:v0.1.4-rc.5` on both architectures. Its Go
    toolchain (1.26.11), base image and Go modules are the ones main
    builds; v0.1.4's own image is built at the tag.
  - `ghcr.io/cloudnative-pg/postgresql:17.12-system-trixie` and
    `18.7-system-trixie`, the images #306 pins.
  - `rancher/k3s:v1.36.7-k3s1` and `alpine:3.24.4`, to judge whether
    moving to them would help.
- `govulncheck` v1.7.0 on `./cmd/... ./internal/...` and each example
  module (the audit's `go` job, and a local `-show verbose` run).
- `npm audit` in `studio/` and `website/`.

Since the v0.1.3 review, the inventory lost Longhorn, the old registry
and the pre-upgrade candidates, so it is 29 images instead of 42.

## Runtime images

Counts are distinct high and critical advisory IDs on `linux/amd64`; arm64
matches. "Fix" counts advisories with a fixed version upstream of the
image, which Skali can only pick up through a new image.

| Image | High/critical IDs | Fix exists | Disposition |
| --- | --- | --- | --- |
| `cloudnative-pg/postgresql:17.11-system-trixie` | 82 (1 critical) | 51 | Replaced by 17.12 in #306 |
| `cloudnative-pg/postgresql:18.6-system-trixie` | 48 (1 critical) | 17 | Replaced by 18.7 in #306 |
| `rancher/k3s:v1.36.5-k3s1` | 38 (2 critical) | 36 | Deferred; see [k3s](#k3s) |
| `rancher/klipper-helm:v0.13.3-build20260727` | 34 | 34 | Upstream Go builds; follows k3s |
| `rancher/mirrored-coredns-coredns:1.14.7` | 22 | 22 | Upstream; follows k3s |
| `rancher/mirrored-metrics-server:v0.9.0` | 20 | 20 | Upstream; follows k3s |
| `rancher/local-path-provisioner:v0.0.37` | 15 | 15 | Upstream; follows k3s |
| `chrislusf/seaweedfs:4.48` | 13 (1 critical) | 13 | Deferred; see [SeaweedFS](#seaweedfs) |
| `rancher/mirrored-library-traefik:3.7.13` | 13 | 13 | Upstream; follows k3s |
| `registry:3.1.2` | 10 | 10 | Alpine OpenSSL/BusyBox and Go stdlib; no newer release |
| `quay.io/jetstack/cert-manager-*:v1.21.2` | 5–6 each | all | Go stdlib and `x/net` in upstream builds |
| `cloudnative-pg/cloudnative-pg:1.30.1` | 5 | 5 | Go stdlib and `x/net` in the upstream build |
| `rancher/klipper-lb:v0.4.17` | 2 | 2 | BusyBox and musl in Alpine; follows k3s |
| `rancher/mirrored-library-busybox:1.37.0`, `rancher/mirrored-pause:3.10.2` | 0 | | |

### PostgreSQL

The 17.11 image's `postgresql-17` package matches 34 high-severity
advisories fixed in 17.12, among them CVE-2026-116304, CVE-2026-116306,
CVE-2026-6460 and CVE-2026-6467. Trivy has no advisory data for the
PostgreSQL Global Development Group's 18 packages, so 18.6 shows none of
them; the 18.7 release notes fix the same set and five more.

Skali gives every application its own credentials, and shared pools host
databases of several projects on one server, so an authenticated-user
code execution reaches other projects' data. That rules out shipping
v0.1.4 on 17.11 and 18.6.

The 17.12 and 18.7 images have no `postgresql-17` or `postgresql-18`
findings. What remains in both:

- **CVE-2026-6653** (critical, libxml2): no Debian fix. Same as v0.1.3.
  PostgreSQL reaches libxml2 only through the `xml` type and functions on
  untrusted documents.
- **CVE-2026-103484** (high, pgvector 0.8.7): no fixed pgvector release
  yet. It needs a crafted vector operation by an authenticated user of a
  database with the `vector` extension.
- Debian packages such as the Kerberos libraries (for GSSAPI
  authentication, which Skali does not enable) and Python (for PL/Python,
  which Skali does not offer), as in v0.1.3.

[PostgreSQL patch updates](postgres-patch-updates.md#2026-12-07-1711--1712-and-186--187)
records the transition review and the live tests.

### k3s

k3s v1.36.5 carries two critical advisories in `github.com/pion/dtls/v3`
3.1.2 (CVE-2026-135388, CVE-2026-135389), fixed in 3.1.13 and 3.1.14. k3s
links it through the embedded registry mirror's peer-to-peer library,
which Skali enables (`embedded-registry: true`); whether that path ever
negotiates DTLS could not be established. The other findings are Go
standard library, `x/net`, `x/crypto` and gRPC advisories.

v1.36.7, the newest patch release, still carries both criticals (pion/dtls
3.1.4), though its high findings drop from 57 to 18. A k3s bump restarts
k3s on every node, so it waits for the next round, together with the
containerd 2.3.8 or newer that Ubuntu 26.04 support needs (#298).

### SeaweedFS

The critical finding is CVE-2026-111497 in Alpine's `brotli-libs` in the
SeaweedFS image. SeaweedFS is a Go binary and does not link the system
Brotli library. The remaining findings are Alpine OpenSSL and BusyBox and
Go standard library advisories. SeaweedFS 4.56 is available; the move
waits for the next round so this release keeps the object store it was
tested with.

## skalid

`ghcr.io/hinkolas/skalid:v0.1.4-rc.5` has eight high findings on each
architecture:

- **Alpine 3.24.3 base, seven:** CVE-2026-140044 (BusyBox HTTP daemon, in
  `busybox`, `busybox-binsh` and `ssl_client`), CVE-2026-107494 and
  CVE-2026-124709 (OpenSSL QUIC denial of service, in `libcrypto3` and
  `libssl3`). skalid is a Go binary that uses Go's TLS, never runs
  BusyBox's `httpd`, and uses the shell only for the bootstrap user Job.
  Alpine 3.24.4 still ships the same package versions, so a base bump
  would not clear them.
- **Binary, one:** CVE-2026-78661 (GO-2026-6860) in `golang.org/x/net/html`
  0.60.0, with GO-2026-6866 as a medium. govulncheck confirms skalid never
  calls `x/net/html`.

The binary's medium findings are the chi and OpenTelemetry advisories
below.

## Build and example images

These never ship in an installation.

- **`moby/buildkit:v0.34.1`** (8 critical, 126 high on amd64) and
  **`tonistiigi/binfmt:qemu-v10.2.3`** (13 high) run only in CI and the
  release workflow to build the skalid image.
- **`library/postgres:17.11`** (2 critical, 223 high) is the CI service
  database for tests. Moving it to 17.12 needs a new GHCR mirror and
  follows in the next round.
- **`node:22-alpine`** (1 critical, 32 high) and **`golang:1.26.11-alpine`**
  build Studio and skalid in `build/skalid.Dockerfile` for development
  images; releases copy a prebuilt binary into the Alpine base.
- **Examples** (`alpine:3.22`, `golang:1.26-alpine`, `python:3.12-alpine`)
  carry Alpine BusyBox and OpenSSL findings and, for Python, its own
  advisories. They are starting points for users' own images.

## Go modules

`govulncheck` reports no vulnerable symbol called. It lists, as present but
not called: GO-2026-6860 and GO-2026-6866 (`x/net/html`) and GO-2026-5932
(`x/crypto/openpgp`, which Skali does not import).

Dependabot also reports two advisories govulncheck does not:

- **GHSA-j6qf-3m9c-vwj3** (chi 5.3.0): `middleware.ClientIPFromXFF` trusts
  forwarded addresses without checking the direct peer. skalid does not
  use it; its own `realIP` middleware reads `X-Forwarded-For` only from
  trusted peers.
- **GHSA-q7gw-24fr-5p69** (OpenTelemetry SDK 1.45): attribute values made of
  U+FFFD runes bypass `AttributeValueLengthLimit`. skalid sets no such
  limit and exports traces only when an OTLP endpoint is configured.

The fixed versions (chi 5.4.0, OpenTelemetry 1.47) pull newer gRPC,
go-openapi and Prometheus modules, so they wait for the next round rather
than widen the stable release.

## npm

After #305 (cross-spawn 7.1.2, minimatch 11.0.10, both reached only
through eslint), `npm audit` reports zero findings in both packages.

## Next round

- k3s with containerd 2.3.8 or newer and pion/dtls 3.1.14 or newer, which
  also lifts the Ubuntu 26.04 refusal (#298).
- SeaweedFS 4.56.
- chi 5.4.0, OpenTelemetry 1.47 or newer, and `golang.org/x/net` 0.62 or
  newer.
- The CI PostgreSQL service image at 17.12.
- Re-check Alpine for BusyBox 1.37.0-r32 and OpenSSL 3.5.10 in a point
  release, and pgvector and libxml2 for fixes.
