# Developing Skali

This page is for working on Skali itself. Using Skali is covered by the
[README](../README.md).

## Components

- **`skalid`** (`cmd/skalid`): the control plane. REST API plus the
  reconcile controller. Runs inside Kubernetes in production and carries the
  operator commands (`user`, `migrate`, `seed`, `backup-worker`).
- **`skali`** (`cmd/skali`): the CLI. Owns manifest, build, terminal, and
  local-development workflows and uses the public API for remote state
  changes. Its `skali cluster` group is the privileged host-level lifecycle
  (k3s, the installer-owned bundle); nothing else administers production
  Kubernetes.
- **`skali-hostd`** (`cmd/skali-hostd`): the installer-owned Linux host
  service on reconciled clusters. Every node runs the outbound-polling agent;
  servers also run the TLS enrollment coordinator. Independent of `skalid`
  and the product database. It also carries platform updates: the
  coordinator hands each node an `upgrade` action naming a release, the
  agent downloads that release's `skali-hostd` from GitHub (verified against
  `checksums.txt`), swaps itself, restarts, and the new binary moves k3s to
  its own pin; the leader then converges the bundle to the release's images.
  `skalid` only writes the desired version into the cluster state (the
  Studio's Updates page, `internal/updates`); it never executes on a host.
  Both units read `/etc/skali/hostd.env`, where `SKALI_RELEASE_BASE` can
  point downloads at a mirror or a test server.
- **`studio/`**: the Studio, a static SvelteKit SPA. Browser requests go
  directly to the Go API at `/api/v1/*`; Go owns the HttpOnly session cookie.
  `task build:studio` builds and copies assets into `internal/studio/dist`, and
  `task build` embeds them in `skalid`. There is no production Node service.
  Vite proxies `/api` to the local daemon during development.
- **`website/`**: the public site at skali.dev, a prerendered SvelteKit build
  deployed to GitHub Pages by `.github/workflows/pages.yml`. It also serves
  `install.sh` and the editor schemas; see `website/README.md` for where
  each comes from and when the site redeploys.

Release operations are explicitly identified in `updates.json`, a second data
entry in the authoritative cluster ConfigMap. It records release metadata and
fresh coordinator reports independently of `state.json`; alpha.4 writers
preserve the sidecar when re-encoding their older state schema. Both entries
share the ConfigMap's compare-and-swap transaction. Same-release repairs use
the existing resumable node-step journal and do not become topology changes.
The aggregate update status is shared by API validation, the Studio, and the
authenticated CLI. Convergence additionally requires exact host/coordinator
versions, the release's Kubernetes pin, and a completed exact platform rollout.
See [operator update guidance](updates.md), including bootstrap and recovery.

Auth is email and password (argon2id) with optional TOTP 2FA and backup
codes; sessions are opaque bearer tokens (sha256 at rest, 30-day sliding
expiry, instant revocation). There is no signup; users are created by an
admin. Access is one role ladder (`none < read < deploy < maintain <
admin`) per project and per environment; see
[`permissions.md`](permissions.md).

## Local setup

Requirements: Go 1.26.12+, Node 22+, [go-task](https://taskfile.dev), Docker
with Docker Compose (for the project Postgres, k3d dev cluster, and image
builds), and sqlc when changing queries.

```sh
# 1. Environment (DATABASE_URL, AUTH_SECRET, ...)
cp .env.example .env    # then set AUTH_SECRET: openssl rand -base64 32

# 2. Start this repository's Postgres 17 on 127.0.0.1:55432.
#    compose.yaml owns its container and persistent volume.
task db

# 3. Migrate and create the first admin
task migrate
task user -- create --email you@example.com --role admin

# 4. Run the API on :7070
task dev

# 5. Point the CLI at it
go run ./cmd/skali remote add dev http://localhost:7070
go run ./cmd/skali remote status

# 6. The Studio (Vite on :5173, /api proxied to the local daemon)
(cd studio && npm ci)
task dev:studio
```

`skalid` reads its configuration from the process environment only, in
development as in production; no binary loads a `.env` file. Task is the
development path: the Taskfile loads `.env` for every task, and variables
already set in your shell take precedence over the file. Run skalid through
`task dev`, `task migrate`, `task user`, and `task seed`, or export the
variables yourself before a bare `go run ./cmd/skalid`, which otherwise fails
naming the first missing variable.

An API-only daemon has nothing to show until something is deployed. `task
seed` (`skalid seed`) fabricates a data-rich installation for working on the
Studio: seven users under `@seed.skali.local` (password `seed-password`,
`ada@` is an instance admin), five projects with several environments each,
memberships and environment cells, a week of deployment history (successes,
a failed rollout, a rollback, restarts, backups, one deployment still in
flight, one environment held by a restore that failed halfway), provisioned
database and bucket claims, and usage, edge, and
storage telemetry for the charts. `task seed:reset` removes exactly those
rows and seeds again; other data is left alone. Cluster observation (health,
pods, the node list) is not seeded and reads as unknown without a cluster.

Working from this repository, `skali dev` builds the `skalid:dev` image from
the working tree automatically (`task dev:image` refreshes it explicitly),
so the local platform always runs your code.

The OpenAPI contract lives in [`api/openapi.yaml`](../api/openapi.yaml) and
is served at `GET /openapi.yaml` (`/api/openapi.yaml` on a cluster); a
router-walk test keeps every registered route in the spec.

### Database migration baseline

`migrations/00001_baseline.sql` is the fresh-install schema for
`v0.1.0-alpha.1`. Future schema changes belong in new, sequentially numbered
Goose migrations starting at `00002`; never squash, rewrite, or renumber
released migrations. Preserve existing installation identities and data with
incremental migrations, and test upgrades against populated databases as well
as fresh installs. Regenerate the store with `sqlc generate` after schema edits.

Use `skalid migrate up` (or `task migrate` in development) to apply the
embedded migrations and their baseline compatibility check. `migrate status`
performs the same check. Direct Goose commands bypass it; reserve them for
disposable development databases, including destructive Down testing.
Databases from the old, unpublished 30-migration history need a separate fresh
installation; see [prerelease safety](prerelease-safety.md) before replacing one.
Run `TEST_DATABASE_URL=... go test ./migrations` to exercise fresh installs,
repeat migration with existing data, baseline rollback/reapply, and refusal of
the old history.

## Manifest tooling

Skali discovers `skali.yml` or `skali.yaml` in the current directory or a
parent; `--manifest` selects one explicitly.

```sh
go run ./cmd/skali validate --manifest examples/hello-world/skali.yml

# The canonical, target-independent compiler IR.
go run ./cmd/skali compile --manifest examples/hello-world/skali.yml

# The Kubernetes objects, without a cluster. Image-sourced apps render
# as-is; build-sourced apps need their digest-pinned image via --image.
go run ./cmd/skali compile \
  --manifest examples/whoami/skali.yml \
  --target kubernetes \
  --env-file examples/whoami/.env.example
```

Every directory under `examples/` is an example, and `go test ./examples`
runs each one through that same offline pipeline, schema to Kubernetes
render, with its `.env.example` as the values. A new example needs its
manifest at the directory root and, when it requires values, an
`.env.example` with placeholders (never real secrets) for exactly those
values. An example that is meant to fail goes in `expectedFailures` in
`examples/examples_test.go`, with the reason.

The editor schemas in [`schemas/`](../schemas/) are generated from the Go
types. `task generate` refreshes schemas, embedded reference catalogs, and the
sqlc store. The documentation-specific commands are:

```sh
go generate ./internal/manifest ./internal/layout ./internal/installer
go generate ./cmd/skali ./internal/skill
go test ./internal/manifest ./internal/skill ./cmd/skali ./examples
npm test --prefix website
```

For a manifest change, update the key's prose row in
`internal/skill/assets/reference/manifest.md`, a compiled `yaml manifest`
example (or explain why the option is intentionally not deployable), and the
append-only ledger in `internal/manifest/changes/`. Number new records after
the current highest revision; never renumber or edit merged records. Include
meaning/default changes as well as new keys. A frozen field inventory from
revision 5 catches unrecorded additions/removals; it is not a golden to refresh.
It cannot detect semantic changes, which still require code review.

For a CLI change, edit the actual command/flag help and run `go generate ./cmd/skali`.
It regenerates the overview/index in `internal/skill/assets/reference/cli.md`
and one page per public command under `reference/cli/`; retired generated pages
are removed. Update the handwritten guides in `reference/cli/workflows/` for
interactions the flag list cannot explain, and assign new command families a
guide in `cliCommandWorkflow`. CI compares
the whole public command tree, including aliases, inherited flags, types,
defaults, and flag groups, against those pages, and checks their links resolve.
`skali skill read cli <command...>` reads one page; `skill read cli workflows`
lists the shared guides. The manifest's change-history
section is generated from the same ledger that `skill read --since` uses.

Tests separately require every manifest key to have a prose explanation,
compile complete examples in the references and README, and keep the installed
skill under `internal/skill/assets/skill/` free of release-bound grammar. Website
tests check that stable and RC schemas are published under different versioned
URLs. Floating website docs/schema URLs follow stable; release-specific schemas
are available for RCs too (see [website maintenance](../website/README.md)).

When a compiled
default changes, refresh the revision and render goldens with
`UPDATE_GOLDEN=1 go test ./internal/revision ./internal/kubernetes` and read
the diff before keeping it.

## Tests

Start with the smallest relevant suite, then run broader integration coverage:

```sh
task test:db                    # all Go tests with project Postgres
task test:substrate             # substrate unit/DB tests; no live cluster
task k3d:up                    # explicit disposable live-test cluster setup
task test:live:substrate:buckets -- -v -run '^TestLiveBucketContracts$/^Quota$'
task test:live                  # complete live coverage
(cd studio && npm test && npm run check && npm run lint)
```

See [Testing Skali](testing.md) for prerequisites, every named suite, the
change-to-test matrix, fixture ownership, selector migration, profiling, and
recovery from interrupted runs. `task test:live` retains full coverage; focused
commands are the iteration loop. Never run simultaneous substrate invocations
against the same cluster.

## Building

```sh
task build          # bin/skalid, bin/skali, bin/skali-hostd (linux)
task install:cli    # the CLI into ~/.local/bin with the version stamped
task install:server # source install: build everything and run the installer
```

Releases are cut by tagging `v*`: goreleaser builds the binaries and
`install.sh`, and the workflow publishes the multi-architecture `skalid` image with its embedded Studio.
The bootstrap script defaults to `SKALI_CHANNEL=stable`; `SKALI_CHANNEL=beta`
includes alpha, beta, RC, and stable releases, selecting the highest version.
`SKALI_VERSION=vX.Y.Z` pins an exact tag and overrides channel selection.
It resolves the release once before fetching the CLI, host daemon, and checksums.
`skali upgrade` is the same selection in Go (`--channel`, `--version`) for a CLI
that is already installed; `internal/updates.GitHubFeed` ranks releases for it
and for the Studio's update scan alike.
Tag with `task release:tag V=v0.1.0` rather than `git tag` by hand: it
validates the goreleaser config, refuses a dirty tree, a branch other than
main, a HEAD that is not origin/main, a malformed version, or a tag that
already exists, then confirms before pushing. Prerelease suffixes are
dotted `-alpha.N`, `-beta.N`, `-rc.N` only (the version package and the task
reject `-rc1`); such a tag becomes a GitHub prerelease that does not move the
`latest` image tags and is offered only to beta-channel clusters. Plain
`v0.y.z` tags are full releases; the leading zero is the initial-development
signal, not a prerelease.
The workflow also attaches `release.json` (`skali-schema --schema release`),
which names the k3s pin the release installs; the update scanner shows it
and the coordinator checks the k3s move against it before any host changes.
The daemon's daily scan reads the GitHub releases API (`SKALI_UPDATE_SCAN`,
`SKALI_UPDATE_FEED_URL` in `.env.example`). A scan that fails is recorded
with a kind (offline, not found, rate limited, unavailable, invalid) that the
Software update page turns into a notice, and is retried hourly until the
feed answers again. The last release stays visible. New cluster upgrades
require a successful check of the target tag when scanning is enabled.
Version pins for k3s, k3d, CNPG, cert-manager, and SeaweedFS live in
their packages next to their checksums; bump them together. A PostgreSQL
pool image bump moves existing pools too; follow
[PostgreSQL patch updates](postgres-patch-updates.md).

Before cutting a release, repeat the [dependency review](dependency-review-v0.1.3.md).
The daily/manual `audit.yml` checks Go and npm advisories separately from
release CI. Its manual `images=true` input also inventories and scans bundled,
build and example images on both Linux architectures and
uploads dated reports. Review findings and record dispositions against the
actual candidate; a green source scan does not assess third-party images.

### Withdraw a release

Edit the GitHub release title to start with `[withdrawn]`, for example
`[withdrawn] Skali v0.1.5-rc.1`. The prefix is case insensitive. Add the
reason, affected versions and recovery advice to the release notes. Leave
the tag, binaries, checksums and container images in place. Removing the
prefix makes the release eligible again.

The title is the switch. A warning in the notes alone has no effect on
selection. Check both the releases listing and the entry for that tag
after editing, including any mirrors. Older clients ignore the marker.
See [withdrawn releases](updates.md#withdrawn-releases) for the limits.

## Layout

```
api/           OpenAPI 3.1 contract (embedded, served by the daemon)
cmd/skalid     control plane: serve (default) | user | migrate | backup-worker
cmd/skali      CLI: dev, deploy, cluster, remote, and the rest
cmd/skali-hostd  host agent and enrollment coordinator for managed nodes
migrations/    goose migrations (embedded; also sqlc's schema source)
query/         sqlc query sources, generated into internal/store
schemas/       generated editor schemas (manifest, init, node, layout)
examples/      complete example projects
internal/
  api/           HTTP layer: router, access classes, handlers, SSE
  auth/ authz/   users, sessions, 2FA; the role ladder and route policy
  backup/        environment snapshots to an external S3 target
  build/         build engine: context hashing, buildx, digest imports
  bundle/        installer-owned skali-system bundle: render, apply, waits
  client/        typed REST client used by cmd/skali
  clusterstate/  enrollment coordinator and agent protocol (mTLS)
  compiler/      normalized project IR, references, dependency graph
  deploy/        deployment coordination: plan, artifacts, promotion
  hostdaemon/    skali-hostd agent loop
  installer/     host lifecycle: install, join, init, upgrade, diagnose, repair
  journal/       runs, steps, attempts, logs, SSE fan-out
  kube/          cluster client, server-side apply, field ownership
  kubernetes/    compiler IR to Kubernetes object rendering
  localdev/      the disposable local platform (k3d)
  manifest/      strict skali.yaml parser, diagnostics, schema generation
  metrics/       usage sampling: nodes, services, storage
  observe/       in-memory observed store fed by LIST/WATCH
  reconcile/     level-triggered kernel: apply, prune, health, activation;
                 caches per-environment health for list endpoints
  registry/      managed registry client and token protocol
  skill/         the agent skill: `skali skill install` and `skali skill read`
  store/         pgx glue plus sqlc-generated queries
  substrate/     shared Postgres (CNPG) and S3 (SeaweedFS) provisioning
  updates/       release scan, update settings, and the cluster-state bridge
  valuestore/    versioned, encrypted, write-only environment values
studio/           the Studio (SvelteKit)
website/          the public site at skali.dev (SvelteKit, GitHub Pages)
```

List and overview surfaces read what the kernel already knows: every
reconcile pass records the environment's worst service health in memory
(`internal/reconcile/health.go`), and `GET /v1/projects?include=summary`
serves that verdict in one batch read. No list endpoint runs the status
projection or a per-item database read in a loop; detail endpoints such as
`GET /v1/environments/{id}/status` project on demand. The Studio follows
the same rule: the shell loads only what every page needs, and each page
fetches its own data.

Run `scripts/check-release-snapshot.sh` to rehearse a clean, nonpublishing release and verify its metadata against the built CLI.

### Static Studio builds

`task build` and the source Dockerfile build the Studio before compiling
`skalid`. GoReleaser does the same for releases and `task release:snapshot`
(including snapshots with Docker skipped), so these commands require Node 22.
CLI-only installation and ordinary Go tests do not require a frontend build.
A plain `go run ./cmd/skalid` without built assets keeps the API available and
returns 503 for Studio requests; use `task dev:studio` for hot reload.

Set `SKALI_COOKIE_SECURE=false` only for a bare `go run ./cmd/skalid` over
plain HTTP, as in `.env.example`; the local platform (`skali dev`) serves
https on the default ports from a development CA and keeps cookies secure
like a managed installation. The static
conversion targets fresh installs; recreate disposable clusters that used the
separate Studio deployment. New installations and subsequent upgrades only
need the daemon image; there are no web-image flags or `web` init-config block.
