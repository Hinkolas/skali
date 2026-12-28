# Cluster installation and maintenance

Read with `skali skill read cli workflows cluster`.
[CLI overview and command index](../../cli.md).

Host commands run on the managed Linux node (usually with sudo): Debian or
Ubuntu LTS. The installer checks that AppArmor allows processes in a container
to signal each other. Use v0.1.5-rc.5 or newer on Ubuntu 26.04. The macOS CLI
supports remote API operations and Docker-based `skali dev`. Bare `skali cluster`
opens the maintenance menu. `cluster install` prepares a node, `cluster create` creates a reconciled
seed/coordinator, and `cluster init` initializes the platform. `--config` reads
node/init configuration respectively; `--layout` asserts intended membership.
These are distinct documents with their own schemas, not project manifests:
`skali-node.schema.json`, `skali-init.schema.json`, `skali-layout.schema.json`,
under the same release-specific schema directory as `skali.schema.json`.

Managed clusters store images in a private SeaweedFS bucket automatically.
The cluster must cover application, database, object-storage, registry and
edge. Give a single server all five capabilities. Skali runs two registry
pods on distinct hosts when at least two nodes have the registry capability.
A single storage node still has one copy of image data.

For an existing filesystem registry, back up the source and verify storage
placement and capacity before a coordinated `cluster upgrade`. Starting
with v0.1.5, the update pauses writes, copies and verifies the images,
then switches to S3. Automatic updates wait for approval. Approve
interactively or pass `--yes --approve-registry-migration` for a planned
unattended update. Retry an interrupted update through the update flow.
From v0.1.4, use the new CLI with an exact `--version` and keep it open
until the updated API receives approval. If disconnected, review the
pending request in Software Update. Correct missing storage placement
by staging only the addition of `object-storage` to existing capabilities
with `cluster node capabilities`, then approve and retry the same update.
Use `--recover --version <target>` on a controller if the API is unavailable
after checking that deployments and backups have stopped.
Outside an active update, a reconciled installation can also run
`cluster migrate-registry --yes` on the installation server.
Repeat to resume. Use `--abort --yes` only before commit. After commit,
repair forward on S3. Skali automatically deletes the original registry
volume 24 hours after success if storage and identity checks pass.
Check Software Update for cleanup status. To request earlier deletion,
run `cluster migrate-registry --retire-source --yes` on the installation
server. Skali verifies directory removal before releasing the host.

`cluster token` issues a join invitation; `token list` and `token revoke`
inspect/revoke invitations. `cluster join` accepts `--token`, `--token-file`
(`-` for stdin), or `SKALI_JOIN_TOKEN`, and can resume saved enrollment.
The two flags are mutually exclusive; either overrides the environment variable.
`cluster node capabilities`,
`node remove`, and `node restore` stage topology changes; `cluster plan`
reviews them, `cluster apply --wait` converges them. `cluster changes import`
replaces the candidate from an already-enrolled layout, and `changes discard`
drops the candidate. `node forget` finalizes an unreachable removed host;
it cannot perform cleanup on that host.

DNS for every route and platform domain points at edge nodes, or at a TCP
load balancer in front of them (never one that terminates TLS: Traefik
issues the certificates). Behind such a balancer, `init.yaml`'s
`edge.proxyProtocol.trustedIPs` (or `cluster init
--proxy-protocol-trusted-ips`, `none` to turn it off) names the addresses
the balancer connects from; enable PROXY protocol on the balancer for ports
80 and 443 only after that init run, so applications and the control plane
see visitors' addresses instead of the balancer's.

`cluster status`, `diagnose`, and `repair` inspect health and recover scoped
problems. `diagnose` also reports the registry and platform domain
certificates: one still being issued is a warning that shows the ACME
challenge's state and whether the domain resolves from the host, and a
failed issuance is a failure that `repair` retries right away instead of
after cert-manager's backoff (up to 32 hours). Deploys push to the
registry domain, so until its certificate is issued the upload fails with
`tls: unrecognized name`. `cluster addresses` declares addressing, `rebalance` reconciles
placement, and `tier` applies available database availability. Read their individual
entries for prerequisites and flags. `cluster reset-password` is controller-side account
recovery; `cluster uninstall` removes the selected scope after confirmation.

`cluster upgrade` normally submits a managed update through the authenticated
remote API and needs no local root session. `--wait` observes the accepted
operation; `--version` pins a target, which must not exceed the installed CLI.
`--recover` is the explicit controller-side recovery path. `--image-tar` and
`--hostd-bin` are source-install inputs, not ordinary release selectors.
Environment backups do not back up the control-plane database, installation
record/encryption key, or registry; full installation recovery remains manual.
The hidden `cluster restore` placeholder is not an available recovery command.
