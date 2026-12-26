# Application storage

Skali provisions a persistent volume for every `volumes` entry an
application declares. Managed Linux clusters and Docker-based local
development use the k3s `local-path` provisioner.

Application volumes are local to one node. Declared sizes are advisory,
per-volume usage is not measurable, and a lost node disk means lost volume
data. `skali plan` and `skali deploy` warn when a manifest declares volumes.
Use environment backups to protect their contents. Volumes removed from a
manifest are retained; see [limitations](limitations.md).

```yaml
applications:
  files:
    image: example.invalid/files:1
    volumes:
      data:
        mountPath: /data
        size: 10GB
```

## Where data lives

| Data | Backing | Behavior |
| --- | --- | --- |
| Application volumes | `local-path` | A volume pins its workload to one node; no replication or size enforcement. |
| Managed registry | Internal S3 (SeaweedFS) | Registry pods can move between registry nodes. Image redundancy depends on the storage pool. |
| Managed databases (CNPG) | `local-path` | PostgreSQL replicates at its own layer according to the database's availability tier. |
| Object storage (SeaweedFS) | Local hostPath disks | SeaweedFS replicates object bytes at its own layer; bucket directories live in the shared PostgreSQL pool. |

Each application's temporary storage (its writable container layer, logs,
and emptyDirs) is measured from the kubelet and shown in the Studio.
`resources.limits.temporaryStorage` caps it: the kubelet evicts a pod that
exceeds the limit. This is separate from persistent volume capacity.

## Managed registry storage

Every managed installation stores images in a private SeaweedFS bucket,
even on a single server with no application buckets. Skali provisions it
during `skali cluster init`. No storage flag or external S3 account is needed.
Existing scripts can still specify `storage.registry: s3` or
`--registry-storage s3`. Init rejects `filesystem`.

The cluster must cover all five capabilities. Assign `application`, `database`,
`object-storage`, `registry` and `edge` to the same server or distribute them
across nodes. One storage host holds only one copy of image data.

Coordinated software updates [migrate an existing filesystem registry](#migrate-a-filesystem-registry)
to internal S3. Re-running init, repairing the cluster or upgrading from a
local image tar cannot perform that migration. Local development with
`skali dev` keeps its registry on disk.

With one registry host Skali runs one pod. With two or more it runs two pods on
distinct hosts. Applying a change to the set of registry hosts rolls the
pods onto eligible nodes before draining a departing host. Keep at least
one host with each capability.

During a rolling update a new pod can share a host with a pod from the
previous revision. This lets two hosts complete an update while the old
pods continue serving. A disruption budget allows one voluntary eviction
at a time. On a single host, draining the only pod interrupts service.
If a registry pod loses access to S3, Kubernetes stops routing new requests
to it. The container stays alive and can recover when storage returns.
Clients may need to retry a request interrupted by pod loss.

Registry pods serve downloads directly through the usual registry address.
They share upload state and have no data PVC. Image data and unfinished
uploads use the private `skali-registry` bucket in the cluster's
SeaweedFS store. Allow space for temporary copies during large pushes.
Application bucket operations and environment backups exclude this bucket.

The controller keeps the source credential in `skali-platform` and publishes
the `skali-registry-s3` Secret in `skali-system`. The registry only receives
its bucket-scoped credentials and a separate upload signing secret. During
key rotation the old key remains valid until all pods using it have exited.

The installer starts `skalid` first so it can provision storage even with
no application buckets. Keep the bootstrap images accessible independently
of this registry. If setup stalls, run `skali cluster diagnose` on a server.
The registry storage check lists the bucket using the registry's own
credentials. Inspect the `skalid` logs and the object store before retrying
init with the same configuration. A missing bucket after initialization
requires recovery of the store.

### Check registry health and capacity

Run `sudo skali cluster diagnose` on a server. The registry storage check
shows the backend, the ready pod count and the hosts serving requests.
It excludes draining pods and the isolated migration preview. A failed
authenticated listing is an error. A successful listing proves the
registry can reach its bucket with its own credentials. To verify an
image, pull it by digest on a node without the layers cached.

For S3, two further checks warn about risks even when pulls still work.

- **Registry pool** shows master readiness, the target copies per volume,
  usage of the private bucket and replication across the entire shared
  store. Live bytes exclude deleted data. The larger figure includes
  data awaiting vacuum. Both count a replicated volume once. Compression can
  make these numbers smaller than the image sizes. Small objects
  can live in filer metadata. A missing volume report cannot establish
  that the bucket is empty.
- **Registry metadata** tests a directory listing, counts ready filers
  and checks the PostgreSQL cluster backing them. Check its members and
  replication mode even if the bootstrap database has a standby. The
  shared pool can retain its original size as the cluster grows.
  A single instance is a point of failure. Asynchronous replication can
  lose recent changes during failover. Recovering the image bytes alone
  cannot rebuild the directory that locates them.

Check the number of **new volumes** the pool can place before large
imports. It accounts for free slots on distinct servers. For example, with
two copies and 10 free slots on one server and 2 on another, the pool can
place 2 more volumes. Multiply by the displayed volume limit to estimate
additional growth. Existing writable volumes may still have space even
when this number reaches zero. The estimate changes as other buckets and
workloads use disk.

Budget for application buckets, unfinished uploads, temporary multipart
copies and old data awaiting vacuum. Two copies of a 1 GiB layer need
roughly 2 GiB across the storage hosts after cleanup. If a full temporary
copy overlaps the final write, allow roughly 4 GiB during that push.
Leave additional space on each node for its own container image cache.
Avoid starting a migration or draining another storage host while copies
are missing or placement changes are pending.

### Plan for pull outages

Registry hosts, object-storage hosts and database hosts can overlap.
Evaluate each dependency when planning maintenance.

| Topology | What to expect during a failure |
| --- | --- |
| One registry host | Losing the host interrupts pushes and pulls, even with replicated S3. |
| Two registry hosts | A surviving ready pod can serve retries if storage, metadata, routing and token issuance still work. |
| One storage host | One volume copy, master and filer. Losing the host interrupts storage access. Losing its disk can destroy every image. |
| Two storage hosts | After replication converges, the data has two copies. There is still one master. Losing its host can interrupt pulls and the remaining host cannot place new two-copy volumes alone. |
| Three or more storage hosts | Three masters can retain quorum after one loss. Volumes still target two copies. Verify the surviving filer and metadata database before relying on pulls. |

Before removing a storage host, check master placement with
`sudo k3s kubectl -n skali-platform get pods -o wide`. On a two-host
cluster, keep the node running `seaweed-master-0`. Its local volume pins
the master to that node. Removing it can leave the master pending even
when Skali reports the new topology has converged. Automatic cleanup
of the old registry claim leaves the SeaweedFS master volume in place.

Expect retries while Kubernetes and SeaweedFS detect a lost host. In a
two-host test, the non-master host went offline. A bucket listing worked
while a blob pull timed out after 20 seconds. A retry took 30 seconds and
returned the correct digest before the host rejoined. Recovery time
will vary with the failure and the cluster.

Running containers can continue while new deployments and restarts that
need a pull fail. A cached start does not prove registry recovery.
Restore access to the master, filer and PostgreSQL pool, wait for the
registry pods to become ready, then verify a cold pull and a test push.
Replication cannot recover an accidental deletion. Keep an independent
recovery plan for both the object data and the metadata database.

### Retention and garbage collection

Leave bucket expiry off. A layer can be shared by multiple manifests,
including cached imports and rollback revisions addressed only by digest.
Deleting objects by age can break those images. Skali does not currently
schedule [registry retention](https://github.com/Hinkolas/skali/issues/129)
or garbage collection.

For planned [Distribution garbage collection](https://distribution.github.io/distribution/about/garbage-collection/),
use a maintenance window outside migration, upgrades and node changes.
Protect required digests and their child manifests. Pause imports, pushes
and deletes, drain active uploads and verify every replica is read-only
or stopped. Keep replacement pods from accepting writes. Run a dry run
against the active registry root, review the candidates, then run only
one collector for that root. Keep writes paused through the entire sweep.
Verify cold pulls of current and rollback images before reopening writes.
If you cannot maintain the write pause, defer collection.

### Migrate a filesystem registry

A [coordinated software update](updates.md#registry-migration-during-updates)
handles this after you approve the registry write pause. The elected controller
streams the data from the original registry pod. Another controller can
resume the same copy if leadership changes.

Before the update, check that the registry volume is pinned and bound,
at least one node has the `object-storage` capability, and each controller
can reach the public registry hostname with a trusted certificate. Back
up the source and keep all storage nodes available.

If SeaweedFS is already running, use the v0.1.5-rc.2 or newer CLI on a
controller to check the source and the live storage pool **before** starting
the update. This command reads the existing cluster without creating a
bucket, pausing writes or starting an update.

```sh
sudo skali cluster migrate-registry --check
```

Skali needs usable space for twice the registry size across the pool,
after accounting for replication. The second copy covers temporary writes
and uneven placement. For example, a 16 GiB registry needs 32 GiB of
logical capacity, or 64 GiB of physical capacity with two copies. Each
replica of a volume must fit on a different host. A single host with a
large disk cannot supply both copies.

For each volume server, Skali keeps 10% of the disk plus 64 MiB free and
allows existing writable volumes to grow to their configured limit. It
counts only whole new volumes that fit within both the remaining disk
space and the master's free slots. Even an empty registry needs room for
one new volume. The estimate does not reserve space against other writers.
Skali checks again before pausing writes and during the copy. If the
store has yet to be provisioned, the update checks it after startup.

To measure the source alone, run the same command Skali runs in the
registry container.

```sh
sudo k3s kubectl -n skali-system exec deployment/skali-registry -c registry -- du -sk /var/lib/registry
```

The result is in KiB. Node image usage measures the container runtime
cache and cannot tell you the size of the registry. Other workloads may
consume free space during migration.

Pause deployments, cache imports and any external garbage collection.
Choose a maintenance window long enough to read the entire registry
several times. Skali starts the store, checks replication and capacity,
and makes the old registry read-only. Pulls can continue except during pod
replacements. Push, import and delete requests fail during the write pause.
Restart unfinished uploads afterward.

Skali copies the Distribution tree under a unique prefix in the private
bucket, excluding unfinished uploads. It checks every object's SHA-256,
then reads tags, revisions and their content through a separate read-only
registry. It tests the stable node and public routes before committing
S3 and enabling writes. Skali then pushes a unique test image, pulls it
without a local cache, checks the bytes in the migration's S3 directory
and deletes the test image through the registry. A failed check stops
the update with the original PVC still bound.

Use **Software update** or `skali cluster upgrade --wait` to follow the
operation. If the update fails, correct the problem and retry the same
software update. Registry writes may remain paused until it succeeds.
Before commit, a retry reads the frozen source and checks existing S3
objects by size and SHA-256. It budgets for twice the bytes still missing
or damaged, using the same placement rules. Skali copies those files again,
then verifies the entire copy. Unexpected keys, invalid source
digests and failed reads stop the retry. This extra pass can extend the
write pause. After S3 is committed, retries finish the rollout on S3.

### Standalone migration recovery

These commands apply only to a migration started outside a software update.
Run them on the installation server. Use `sudo skali cluster status` to
see the migration phase. A standalone migration blocks topology changes
and software updates until it finishes or is aborted.

```sh
sudo skali cluster migrate-registry --yes
```

- **Preparing or copying** — Fix the cause and repeat the same command.
  It rechecks previously copied objects. To restore filesystem writes,
  run `sudo skali cluster migrate-registry --abort --yes`. If interrupted
  while aborting, repeat the abort. Skali leaves the abandoned prefix
  untouched. A new migration uses another prefix, so budget for these
  bytes until you can reclaim them safely.
- **Committed** — Repeat the migration command to finish the rollout.
  The cluster has selected S3 and may already have accepted new writes.
  Rollback to the old PVC is blocked. Recover the S3 store if necessary.

### Retire the original volume

Skali retains the original registry volume for **24 hours** after the
software update succeeds or the standalone migration finishes. This is
a safety window for the pre-migration data. New pushes go only to S3.
Take a separate backup before upgrading. Check **Software Update** in
Studio or the Apple app, or run `sudo skali cluster status` on a controller
to see the schedule and any cleanup problems.

When the cluster is idle, the coordinator checks the installation and
migration ID, SeaweedFS replication, the registry bucket and a migrated
manifest blob when available. It repeats the push, pull and deletion test.
It verifies the original claim and volume UIDs, the binding, the host and
the default k3s `local-path` directory. It requires the `Delete` reclaim
policy and checks that no pod references the claim. If a check fails,
Skali keeps the source and retries. For example, garbage collection of
the sampled manifest during retention can block cleanup. Investigate
missing data before removing any storage manually.

Skali deletes only the original `skali-system/skali-registry-data` claim
with Kubernetes UID and resource version preconditions. The provisioner
removes the data. Skali waits for the claim and volume to disappear and
for the original host's agent to confirm the directory is gone before
releasing the host for removal. Containerd image caches stay untouched.
A restart or coordinator change resumes cleanup from the journal.

To request **early deletion** after checking your backup and migrated
images, run this on the installation server. The same checks apply.

```sh
sudo skali cluster migrate-registry --retire-source --yes
```

Migrations completed by earlier builds without a cleanup schedule keep
their manual retirement procedure. After archiving and removing the
original claim and volume yourself, run the same command to release
the host. Skali never automatically deletes those older sources.

## Resizing

Skali rejects a reduction in a declared volume size before deployment.
The local-path provisioner also does not support expanding existing claims;
increasing their requested size is rejected by Kubernetes during apply.
The host disk's free space limits what can actually be stored.

## Removed storage backend

Longhorn is no longer supported. The storage-driver prompt, CLI flag,
Longhorn migration command, and automatic iSCSI prerequisite
installation have been removed. Older init files declaring `storage.driver:
local` still work; new configurations can omit the block. An installation
record selecting another driver is refused before initialization or bundle
reconvergence; there is no automatic conversion of existing volumes.

Packages and host configuration installed by an earlier release are not
removed during an upgrade, since other host software may use them.
