# Cluster updates

A managed cluster has one Skali release. **System → Software update** and
`skali cluster upgrade` submit the same durable operation: update host services
on controllers serially, then agents serially, reconcile the shared platform,
and verify every component. You do not SSH into each node to update it.

`skalid` runs inside Kubernetes and serves the API and Studio. Each node also
runs `skali-agent.service` from the `skali-hostd` binary. Controllers run
`skali-coordinator.service` from that binary too. Those host services manage
installation, enrollment, and updates even when the platform is restarting.
Kubernetes changes only when the selected release changes its pinned version;
an ordinary Skali update does not unnecessarily restart Kubernetes.

## Host updates in v0.1.5-rc.5

Updating from v0.1.4 or RC4 upgrades k3s to v1.36.8+k3s1 and restarts it
on each node. Allow for API interruptions and PostgreSQL pod restarts during
the CloudNativePG operator update. The PostgreSQL versions stay at 17.12
and 18.7. [Upgrade Skali before moving hosts to Ubuntu 26.04](limitations.md#ubuntu-2604-needs-an-updated-container-runtime).

Existing S3 registries keep their data and skip the filesystem copy. The
upgrade waits for the new daemon to reconcile the registry policy and
for the SeaweedFS filers to finish rolling out. For browser uploads, list
every header requested by the browser in the bucket’s `cors.allowedHeaders`,
including `content-type` when needed. The new gateway rejects preflight
requests for undeclared headers.

If an older CLI reports that the operation is no longer current while k3s
restarts, check Software Update once the API is reachable. If the same
target is still running, repeat the original command with `--wait` to
reconnect. Keep the terminal open through the registry approval step.

## v0.1.3 support scope

Managed cluster hosts run Linux (Debian or Ubuntu 24.04 LTS), with local-path storage
for application volumes and the registry. Longhorn and Skali-managed macOS
cluster VMs have been removed. The macOS CLI, remote cluster updates, and
Docker-based `skali dev` remain supported.

Older local-storage records and `storage.driver: local` init files remain
readable. `--storage-driver`, `cluster storage-migrate`, `--vm`, and node
configuration `vm` blocks are no longer accepted. There is no automatic
migration of Longhorn volumes or managed macOS cluster VMs. These removed
configurations must not upgrade to this release; use the previous release
to export data and retire them explicitly. Application volumes keep their
existing local claims. See
[registry migration](#registry-migration-during-updates) for registry data.

## Normal operation

On a managed installation, select and authenticate the intended remote with
`skali remote add` or your existing remote configuration, then run:

```sh
skali cluster upgrade
skali cluster upgrade --wait
skali cluster upgrade --version v0.1.3-rc.10 --yes --wait
```

The exact version above is an example; it must be a published release with
assets for your nodes. Without `--version`, Skali scans for the newest release
on the cluster's configured stable or beta channel. Stable excludes
prereleases; beta includes them. The CLI shows the remote, target, and whole
cluster scope before confirmation. `--yes` accepts that confirmation; it does
not bypass administrator authorization, reauthentication, cluster health,
deployment, or backup checks. Run with the same user's authenticated CLI
configuration; using `sudo` may select root's separate configuration.

**If the registry still uses a local volume**, review the
[registry migration requirements](#registry-migration-during-updates)
before accepting an update. Registry writes pause while Skali moves images
to S3. Automated scripts must explicitly approve this migration.

Before the confirmation the CLI also lists any bucket still published on the
installation-wide S3 endpoint that older releases offered. Those buckets
become reachable only from their own environment once the update lands; declare `route` on
them and deploy first to keep a public hostname (see `docs/buckets.md`).

`--wait` follows progress. Closing the terminal or losing the connection does
not cancel an accepted operation. Repeating the command attaches to a running
update or offers to retry a failed one. A different target is refused while
an operation is running or waiting for retry.

Studio and the Apple app show the current node, the next node between
steps, and what the coordinator is doing during rollout and verification.
If the API restarts, both keep the last known progress visible and reconnect.
**Update details** shows node identities, host agent and coordinator versions,
Kubernetes versions, heartbeats, and step errors.

The percentage counts completed milestones. Each node counts once, followed
by one milestone for the platform and one for final verification. On a
single-node cluster the node upgrade takes progress to 33%, the platform
rollout to 66%, and successful verification and cleanup to 100%. A long
migration can change the activity several times at the same percentage.
If a step fails, the tracker shows where it stopped until you retry.

The displayed **Skali version** remains the last converged release until fresh
host and coordinator reports, Kubernetes readiness and versions, and the
completed `skalid` rollout all match the target exactly. Different versions
during a rolling update are expected. An interrupted update is never considered
complete merely because the Studio has already moved to the target.

## Withdrawn releases

Both channels skip GitHub releases whose title starts with `[withdrawn]`.
This applies to Software update, automatic updates, `skali upgrade` and
`install.sh` when choosing a version by channel.

With scanning enabled, the daemon checks the exact tag again before
starting a new cluster update, including `skali cluster upgrade --version`.
If the tag was withdrawn or the lookup fails, the update does not start.
A cached offer may still appear until the next scan. Use **Check for updates**
to refresh it. Mirrors must serve GitHub-style release metadata at both
`SKALI_UPDATE_FEED_URL` and `SKALI_UPDATE_FEED_URL/tags/<version>`.

Withdrawal does not cancel an accepted update or downgrade an installation.
Read the release notes before retrying or finishing a partially installed
version. Those paths, explicit controller recovery, and exact CLI downloads
remain available. Installations with scanning disabled make no feed checks.
Versions through v0.1.5-rc.5 ignore the marker, so disable automatic
updates on those clusters if you need to control when upgrades start.

## Finish or retry an update

If the platform is alpha.4 while the recorded cluster or host services are
alpha.3, Skali offers **Finish update** to alpha.4. This does not depend on the
release feed finding something newer or the channel including prereleases.
The highest known installed release is the proposed finish target. A host
behind an otherwise converged cluster also offers same-release repair.

Newly detected divergence needs an explicit **Finish update**, even with
automatic updates enabled. Daily checks still report releases that need
migration approval. Skali installs other eligible releases automatically
on the selected channel. An approval covers one update and survives
service restarts and retries.

A failed operation keeps completed work. Correct the error in **Update
details**, then choose **Retry**, or run `skali cluster upgrade` again. Restore
disconnected nodes before retrying. A newer installed component is never
silently downgraded. Unknown or development versions require investigation;
they are not treated as current. Cancelled and removed enrollment records may
remain in history, including reused hostnames; updates use immutable node IDs
and exclude those retired records. Deleting enrollment history is unnecessary.

## Release migrations

A release can include migrations that run after the node upgrades. The
target coordinator selects required migrations in release order, including
those introduced in skipped releases. It waits for fresh target-version
reports from all agents and coordinators before running them. An older
client can submit the upgrade without supplying a migration plan.

The coordinator saves the plan in `release-work.json` alongside the update
journal in the cluster state ConfigMap. It runs all prerequisite checks
first, then prepares, runs and verifies each migration before applying the
platform bundle. Cleanup runs only after the updated platform and cluster
pass verification. An unfinished plan blocks completion.

A replacement coordinator resumes at the first unconfirmed step. A failed
step requires **Retry**. A handler can run again if the coordinator lost
leadership after changing data but before saving its checkpoint. Handlers
must tolerate that replay and protect their own data writes. Completed
migration IDs persist across releases and same-version repairs.

### Registry migration during updates

Starting with the v0.1.5 release line, a coordinated update moves a managed
filesystem registry to the cluster's internal S3 bucket. This includes
single-server clusters and same-version repairs. Clusters already using S3
skip the copy and the approval step. A single storage host still has one
copy of the data.

Before updating, check the [storage and capacity requirements](storage.md#migrate-a-filesystem-registry).
Apply any missing `object-storage` placement **before** starting the update.
On a cluster with an existing store, run `sudo skali cluster migrate-registry --check`
on a controller using the new CLI first. Older coordinators can start
upgrading hosts before the migration code gets to check capacity.

In Studio or the Apple app, open **Software Update**, choose **Review update**
and approve the migration during a maintenance window. The interactive CLI
shows the same impact before confirmation. For an unattended update, pin
your chosen release and explicitly approve the write pause and automatic
source deletion after the 24-hour retention period.

```sh
skali cluster upgrade --version v0.1.5 --yes --approve-registry-migration --wait
```

`--yes` alone cannot approve a migration. Skali checks approval again when
it records the operation. An ordinary retry keeps that operation's approval.

**Upgrading from v0.1.4.** Disable automatic updates on the old release
to control the maintenance window. It can start host upgrades without
showing the warning. Once all hosts report the new release, the coordinator
starts the new API with the existing filesystem registry still writable.
The update stops for approval. Refresh Studio or reconnect with the updated
Apple app and review the same update. You can also approve it from the CLI.

For unattended updates, install the new CLI first and use the exact
`--version` and both approval flags shown above. Keep the terminal open
until approval is recorded. The launcher waits for the new API even if you
omit `--wait` because v0.1.4 cannot record consent. It submits the upgrade
once and approves only the operation that requested the write pause.
If disconnected, check Software Update and approve the pending request.
Use [controller recovery](#explicit-controller-recovery) if the API cannot
start. Check that deployments and backups are idle before using recovery.

If an older release already started an update with no storage hosts,
stage the addition of `object-storage` on a controller with the new CLI.
Keep every existing capability on each selected node. For example, on
a single server named `seed` with the other four capabilities, run

```sh
sudo skali cluster node capabilities seed application database edge registry object-storage
```

Then approve and retry the software update. It incorporates only additions
of `object-storage` to the existing hosts and rejects unrelated edits.
The coordinator reapplies the affected hosts' labels before creating the
store. Do not start a separate topology apply during the update.

The coordinator starts the target `skalid` image to provision the private
bucket, pauses registry writes and verifies the copy and pull routes.
Progress shows verified objects and bytes. If the source connection drops,
the running coordinator can reconnect up to five times per scan or copy pass.
The registry pod rereads the completed 4 MiB blocks locally. The coordinator
checks their combined SHA-256 digest before resuming the interrupted block.
A mismatch stops the migration.

These checkpoints last only for the current pass. After a coordinator restart
or a manual **Retry**, the copy rechecks existing S3 objects, so the count can
restart. Once the coordinator commits S3, a retry can only finish the S3
rollout. The displayed release changes after final verification.

The update percentage counts release steps. During the copy, follow the
object count as well as the byte count. Thousands of small tag and layer
links can leave the displayed size unchanged. After the copy, Skali checks
images through a separate read-only registry. This step reads the layers
again and can take as long as the copy without reporting individual pulls.

If the update stops, fix the reported problem and choose **Retry** or repeat
`skali cluster upgrade`. Leave the original volume and temporary resources
in place. The standalone migration and abort commands cannot take over an
active update. Skali removes the temporary registry after verification and
schedules [automatic deletion of the original volume](storage.md#retire-the-original-volume)
for 24 hours after the update succeeds. Software Update shows cleanup
separately. A blocked cleanup leaves the completed update in place.

## Explicit controller recovery

When the API is unavailable, a managed controller can submit the operation
using its local cluster authority:

```sh
sudo skali cluster upgrade --recover --version v0.1.3-rc.10 --wait
```

This path requires both `--recover` and an exact published `--version`. It
checks the live platform image, node reports, cluster state, release assets,
architecture support, and version protections. It cannot check deployment or
backup activity in the product database. The CLI states this before confirming;
ensure those operations have stopped before accepting recovery. `--yes` is
available for an operator who has already made those checks.

Recovery never activates after an API or authentication error automatically.
It runs only on a managed controller with local Kubernetes authority. It uses
the same journal and coordinator, so disconnecting still does not cancel it.
It can resume a failed operation only at that operation's target.

### Moving from alpha.4 host services

Use a CLI built from the release containing this coordinated updater. Older
daemons do not expose the new aggregate status or report coordinator versions.
If the normal command reports that the daemon lacks coordinated CLI support,
use the explicit controller recovery command with the **new release's version**
after checking activity. Do not target alpha.4 to install the new updater.
Alternatively, use the previous CLI's platform maintenance path once to
bootstrap the new platform, then select the new release explicitly.

The new journal is stored alongside the old state document in the existing
cluster ConfigMap. Alpha.4 host writers preserve that entry during the rolling
upgrade. Completion requires controllers running the new reporting code; an
old host agent's version alone cannot prove its coordinator restarted.

## Updating the CLI

`skali upgrade` updates the `skali` binary and refreshes managed installed
skills and completions; a managed cluster moves with `skali cluster upgrade`
and the local platform with `skali dev upgrade`. It follows the same
channels as `install.sh`: stable excludes prereleases, beta includes them. The
default is stable, or beta when the installed CLI is itself a prerelease, so an
alpha install keeps following alphas without a flag.

```sh
skali upgrade
skali upgrade --channel stable
skali upgrade --version v0.1.3-rc.10
```

`--version` names an exact published release and cannot be combined with
`--channel`; it is also the way to move back to an earlier CLI release. Every download is verified against
the release's `checksums.txt` before the binary is replaced, and the new binary
must report the target version or the previous one is restored. Shell
completion scripts that `install.sh` or `skali completion install` put in place
are regenerated from the new binary as the last step.

Neither `install.sh` nor `skali upgrade` installs `skali-hostd`. The host
daemon is fetched by `skali cluster install`, `join`, and `repair` on the node
that needs it, from the release the CLI is, verified the same way and cached
under `~/.cache/skali/hostd`. A development build has no release to fetch from
and uses the `skali-hostd` next to its own binary (`task build` puts one in
`bin/`) or `--hostd-bin`. The running `skali-hostd` on a cluster node is only
ever replaced by the cluster update.

On Linux the CLI lives in `/usr/local/bin`, so updating it needs
`sudo skali upgrade`; the command says so before downloading anything. A
development build (anything that is not a tagged release) is refused unless
`--version` says which release should replace it.

## Maintenance paths

Legacy installations without the managed coordinator retain their per-host
`skali cluster upgrade` behavior, using the CLI's release. Explicit
`--image-tar` source-image maintenance also retains its existing host behavior.
These paths sit outside coordinated release updates. They can create version
differences that need a subsequent managed update; they are not the normal way
to install a release across a managed cluster. `--version` and `--wait` apply
to coordinated release updates, and `--recover` cannot use `--image-tar`.

Publishing a release and applying it to a live cluster are separate operator
actions. Building or testing this code performs neither.
