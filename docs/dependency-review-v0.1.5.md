# v0.1.5-rc.5 dependency review — 2026-12-28

All three jobs from the [failed daily audit](https://github.com/Hinkolas/skali/actions/runs/52341584856)
passed locally. Trivy found no vulnerabilities in the RC5 Linux amd64
and arm64 `skalid` images, including the Go executable and Alpine packages.

**The optional image audit remains red.** Across the 18 runtime images,
the number of distinct high or critical advisory IDs fell from 120 to 79
per architecture. Critical IDs fell from five to one. The remaining
critical advisory affects libxml2 in the PostgreSQL images. The comparison
uses the same vulnerability database for the RC4 and RC5 runtime pins.

The [evidence](dependency-review-v0.1.5.json) records input hashes, image
IDs, digests, platforms, counts and report hashes. Trivy 0.76.1 used the
database updated at 13:15 UTC. The inventory covers 29 references on
two platforms. All 56 successful scans matched the requested architecture.
The two missing scans are for the pending Alpine mirror, described below.
No advisories were suppressed. A package match alone cannot establish
whether a particular deployment reaches the affected code.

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
- Studio and the website both passed `npm ci` and `npm audit` on Node 22
  and 24. Checks, tests, lint and production builds passed on Node 24.
  Both now build with [Vite 8.3.8](https://github.com/advisories/GHSA-p4f5-76q4-ffq7).
  Their lockfiles also update [semver to 7.8.6](https://github.com/advisories/GHSA-rfgr-cjwv-66j6)
  and [postcss-selector-parser to 7.1.8](https://github.com/advisories/GHSA-67xj-gfww-g738).
- The Alpine 3.25.1 base carries a high BusyBox advisory. Both daemon
  Dockerfiles require BusyBox 1.38.0-r13 or newer. The local release
  builds used the embedded Studio, the RC5 version stamp and the release
  Dockerfile with the Alpine registry path changed as described below.

## Cluster images

The counts below are distinct high or critical IDs per image. The two
architectures agree. An advisory shared by multiple images counts once in
the overall runtime total.

| Component | IDs | Disposition |
| --- | ---: | --- |
| k3s v1.36.8-k3s1 | 15 | Upgrade the host runtime and its companion images together. |
| CoreDNS 1.15.0 | 18 | Follow the k3s bundle. |
| klipper-helm, klipper-lb, local-path-provisioner | 7, 3, 5 | Follow the k3s bundle. |
| Traefik, metrics-server, BusyBox, pause | 10, 11, 0, 0 | Follow the k3s bundle. |
| cert-manager 1.21.4 solver, injector, controller, webhook | 0 each | Updated the full operator manifest. |
| SeaweedFS 4.59 | 0 | Updated private registry writes and collection deletion for the new API. |
| Distribution 3.1.5 | 1 | BusyBox CVE-2026-124747 remains in the upstream image. |
| CloudNativePG 1.30.3 | 1 | The operator embeds x/net 0.63.0. CVE-2026-97044 needs 0.64.0. |
| PostgreSQL 17.12 and 18.7 | 38 each | Kept both versions. Trivy reports no fixed package versions for these findings. |

Both PostgreSQL images include [CVE-2026-6653](https://security-tracker.debian.org/tracker/CVE-2026-6653)
in libxml2. Review workloads that accept untrusted XML and rescan when
updated images are available. Trivy also flags pgvector
[CVE-2026-103484](https://security-tracker.debian.org/tracker/CVE-2026-103484).
Both images contain pgvector 1.0.0, newer than the 0.8.7 fix. The counts
retain this apparent false positive. Neither image reports a high or
critical advisory against the PostgreSQL server package.

## Build and example images

- The PostgreSQL 17.12 CI service has 57 high or critical IDs including
  CVE-2026-6653 and CVE-2025-68121. It is separate from the managed pools.
- BuildKit 0.35.2 has 33 high IDs on amd64 and 32 on arm64. binfmt has 17.
  Node 24 Alpine has 24. Both Go builder references have one high BusyBox ID.
  The final daemon images include only the compiled daemon with embedded
  Studio assets, runtime packages and certificates.
- The example Alpine and Python bases have one and two high IDs respectively.
  The rebuilt arm64 file-sharing and dev-loop examples have no high or
  critical findings. The Python example retains five medium, one low and
  one unclassified finding.

## Local release checks

The Go test suite, vet, CLI compatibility test against v0.1.4, generated
files and GoReleaser snapshot passed. The Linux daemon builds and scans
covered amd64 and arm64. The VM rehearsals ran on arm64. A fresh Ubuntu
26.04 installation exercised both PostgreSQL pools with the default
AppArmor restrictions. cert-manager issued a locally signed certificate
with the expected DNS name. Public ACME issuance was outside this test.

An initial RC4 upgrade returned success while the replacement gateway
was still starting. With the new readiness check, a second upgrade from
RC4 verified the existing tag, manifest, config and every layer immediately
after completion, then pushed and verified another image. The S3-backed
registry required no migration approval or source volume. All seven live
bucket scenarios passed, including CORS, permissions, credential rotation,
restore fencing and removal.

Single-node and two-node v0.1.4 migrations recovered from coordinator
interruptions during copying and after commit. Cleanup kept the original
volume while S3 was unreachable and while a pod referenced the claim.
After cleanup, a cold containerd pull by tag returned the original digest
on both clusters. The tests advanced the 24-hour retention deadline. The two-node
test also verified two storage hosts per writable registry volume.

These were development rehearsals. The single-node run resumed with the
filer configuration fix. The two-node run included that fix from the start
and reconnected the v0.1.4 CLI to the same operation after a k3s restart.
The RC4 test exercised the subsequent gateway readiness change. A separate
live registry test passed on the final code, including credential rotation
and recovery from a gateway outage.

## Mirror verification before tagging

The new GHCR Alpine 3.25.1 reference returned `MANIFEST_UNKNOWN` on both
architectures. The upstream Alpine image was scanned on both platforms and
used to assemble the local candidates at the exact pinned index digest.
The [mirror workflow](../.github/workflows/mirror.yml) must copy PostgreSQL,
Alpine and BuildKit before CI and release builds consume their new references.
Verify the mirror digests and repeat the image audit with the GHCR references
before publishing. Retain the reports for the remaining upstream findings.
