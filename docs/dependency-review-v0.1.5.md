# v0.1.5 dependency review — 2026-12-28

The three jobs in the [failed daily audit](https://github.com/Hinkolas/skali/actions/runs/52341584856)
pass locally with the dependency changes in `0b8f1a95`. Both locally built
`skalid` images have zero Trivy findings. **The optional image audit still
reports high and critical findings in third-party images.** The cluster
components remain at the versions tested with RC4.

The [review evidence](dependency-review-v0.1.5.json) records the inputs,
platforms, image IDs, digests, counts, critical advisory IDs and report
hashes. Raw reports are local under `.cache/dependency-audit/2026-12-28/`.
Trivy 0.76.1 used the database updated at 13:15 UTC. The inventory from
`scripts/audit-images.mjs` covered 29 references on Linux amd64 and arm64.
All 58 reports matched the requested platform. No findings were suppressed.

## Source and release builds

- Go 1.26.12 fixes GO-2026-7037, GO-2026-7039, GO-2026-7049,
  GO-2026-7051 and [GO-2026-7052](https://pkg.go.dev/vuln/GO-2026-7052).
  The last two also require `golang.org/x/net` 0.64.0.
- chi 5.5.0 and OpenTelemetry 1.47.0 address the additional package
  findings GO-2026-6823, GO-2026-6824, GO-2026-6974 and GO-2026-6975.
  Three examples now use the same patched `x/net` and
  `klauspost/compress` 1.20.2 as Skali.
- govulncheck 1.7.0 reported no findings for `./cmd/... ./internal/...`
  and all four example modules on darwin/arm64 and linux/amd64 using
  the release toolchain.
- Studio and the website both passed `npm ci` and `npm audit` on Node 22.
  Both now build with [Vite 8.3.8](https://github.com/advisories/GHSA-p4f5-76q4-ffq7).
  Their lockfiles also update [semver to 7.8.6](https://github.com/advisories/GHSA-rfgr-cjwv-66j6)
  and [postcss-selector-parser to 7.1.8](https://github.com/advisories/GHSA-67xj-gfww-g738).
- The Alpine 3.24.3 base and its mirrors each have five distinct high
  advisories. Both Dockerfiles require BusyBox 1.37.0-r35, OpenSSL
  libraries 3.5.10-r0 and zlib 1.4-r0 or newer. The local release builds
  used the embedded Studio, the v0.1.5 version stamp and
  `build/skalid.release.Dockerfile`. Trivy scanned the installed Alpine
  packages and the Go binary in each image.

## Cluster images

Counts are distinct high or critical IDs per image. The two architectures
agree for each runtime image. A package match alone cannot establish
whether a particular deployment reaches the affected code.

| Component | IDs | Disposition for this candidate |
| --- | ---: | --- |
| k3s v1.36.5-k3s1 | 46 | Review v1.36.8 separately with host upgrade and restart coverage. |
| CoreDNS 1.14.7 | 28 | Review with k3s, including its DNS changes. |
| klipper-helm, klipper-lb, local-path-provisioner | 40, 4, 20 | Follow the k3s bundle. |
| Traefik, metrics-server, BusyBox, pause | 21, 25, 0, 0 | Follow the k3s bundle. |
| cert-manager 1.21.2 solver, injector, controller, webhook | 9, 10, 12, 11 | Test the full manifest and certificate issuance before moving to 1.21.4. |
| SeaweedFS 4.48 | 20 | Test 4.59 with replicated storage and migration recovery before changing the registry backend. |
| Distribution 3.1.2 | 17 | Test 3.1.5 with registry authentication, shared uploads and recovery from the old filesystem. |
| CloudNativePG 1.30.1 | 10 | Test the operator update separately from the registry migration. |
| PostgreSQL 17.12 and 18.7 | 38 each | No fixed package version reported for these findings. Retain the current pool versions. |

Critical findings requiring review before publication include the following.

- **k3s** contains pion/dtls CVE-2026-135388 and CVE-2026-135389.
  The [previous review](dependency-review-v0.1.4.md#k3s) identified the
  embedded registry mirror as a dependency path. DTLS use remains unverified.
- **k3s, CoreDNS, cert-manager controller and webhook** include
  [CVE-2026-37236](https://github.com/advisories/GHSA-6gx8-r37x-4vw8).
  Exposure depends on using grpc-gateway behind method-based access controls.
  This review did not establish that configuration in those services.
- **SeaweedFS** includes CVE-2026-111497 in Alpine's Brotli library.
  Trivy attributes the critical finding to the OS package. Its separate
  scan of `usr/bin/weed` found no critical advisory.
- **Both PostgreSQL images** include CVE-2026-6653 in libxml2. Review
  applications that process untrusted XML in SQL. The high findings
  include pgvector CVE-2026-103484 and Debian packages. Neither image
  reports a high or critical finding against the PostgreSQL server package.

For comparison, separate amd64 scans found 15 high and zero critical IDs
in k3s v1.36.8, one high each in CloudNativePG 1.30.3 and
[Distribution 3.1.5](https://github.com/distribution/distribution/releases/tag/v3.1.5),
and no high or critical findings in SeaweedFS 4.59 or the cert-manager
1.21.4 controller. These scans do not cover the rest of the replacement
bundles or prove upgrade compatibility. Distribution also lists security
fixes in its release notes beyond what the image scanner reports.

## Build and example images

- The PostgreSQL 17.11 CI service has 112 high or critical IDs, including
  CVE-2026-6653 and CVE-2025-68121. Refresh the mirror before changing CI.
  Managed pools use the versions above.
- BuildKit has 52 IDs on amd64 and 51 on arm64, including critical
  Brotli and OpenSSH findings. binfmt has 17 high IDs. Refresh the
  build mirrors and rehearse multi-architecture builds together.
- Node 22 Alpine has 37 IDs including CVE-2026-137199 in cross-spawn.
  Both Go builder references have one high BusyBox ID. Only static
  Studio assets and the compiled daemon enter the final release image.
- The example Alpine 3.22 and Python 3.12 Alpine images have five and
  two high IDs respectively. Refresh those bases in the example projects
  and rescan before using them in deployments.
