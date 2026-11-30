# Permissions

Status: design agreed and implemented 2026-08-19, in three slices: the
server side (schema, resolver, every route classified and enforced,
registry scope, members/cells/settings API, payload additions), the
management surfaces (`skali access`, `skali env`, the deploy flow
consulting `access`, the Studio's members grid, environment settings,
locked environments, gated controls, the `create_projects` toggle), and the
protection policy with its recorded bypass plus the PriorityClasses. This
file is the description of how access works; every decision it once listed
as open is settled in the text.

## Why

People with access to one Skali installation have very different trust
levels. The motivating team:

- The sysadmin sets up Skali and the hosts and may do everything.
- A programmer works on customer projects but must not reach every project,
  and on the projects they work on they maintain staging while production
  is read-only or promote-only for them.
- A colleague without infra knowledge hosts small internal tools. They own
  their own projects and are a member nowhere else.

Principles:

- One ladder of roles, used at the environment and at the project level
  with the same words. No permission matrices per action.
- The environment is the smallest unit of control. Everything with a blast
  radius or a secret (deployments, runs, logs, values, exec, SQL, credentials,
  backups, routes) is environment scoped. The project is the container and
  the place where the defaults come from.
- Access (who may act) and policy (which kind of act is allowed for anyone)
  are separate axes. Protection applies to admins too; admins bypass it only
  explicitly and it is recorded.
- Deny by default, enforced server-side in one place. The Studio and CLI
  hide, disable, and explain; they never enforce.
- Roles are code, not data: the database stores which role a user has,
  never what a role means.
- Nothing lives in `skali.yml`. The manifest is environment-agnostic and
  whoever can deploy could edit it, so roles, protection, and priority are
  server-side settings.

## The ladder

`none < read < deploy < maintain < admin`. Each step includes everything
below it. The question that places an action on a step: what is the
smallest thing this person needs to change?

| role | on an environment |
|---|---|
| `none` | locked. The environment still appears in the project's environment list (id, name, the fact that it is locked) so names and their collisions are visible, but everything inside it answers 403: no status, runs, deployments, values, settings. |
| `read` | everything visible: status and health, deployments, revisions, runs and run logs (redacted), runtime logs, value names and versions, routes, database and bucket connection info without secrets, backups list, environment settings, who has access to it. |
| `deploy` | change only what code runs: promote into this environment, rollback, restart, redeploy, run cancel, route probe, backup create, and direct deploys whose definition is unchanged (the manifest compiles to the environment's currently active definition version, so only image digests differ). |
| `maintain` | the full blast radius of `skali.yml`: direct deploys that change the definition (services, routes, databases, buckets, including `--allow-destructive`), set and prune values, restore, credential rotation, and the secret-bearing reads: exec, SQL sessions, resolved application environment, credential reveal. |
| `admin` | management outside the yaml: this environment's protection policy, role ceiling, and automatic backup schedule, other users' roles on this environment, lowering priority, delete and teardown, bypassing protection. |

Notes on the placement:

- `deploy` is a change-control boundary, not a secret boundary. A `deploy`
  user ships code that runs with the environment's values, so values and
  the secret-bearing reads live together one step up in `maintain`:
  whoever may change the configuration may also read it. What `deploy`
  gives is "devs ship code, maintainers own topology and config" and
  "anyone may release the tested staging revision to production".
- "Definition unchanged" is an equality check: definitions are
  content-addressed, so the server compares the submitted definition
  version with the environment's active one. No diffing. Consequences: the
  first deploy into an empty environment needs `maintain` (nothing to be
  unchanged against), `--env-file` and `--prune-values` are refused for
  `deploy`, and a promotion may carry a definition change because a
  maintainer already made that revision real in the source environment.
- Raising priority to `high` is not on the ladder; it is an instance-admin
  act (see Priority).

## Instance layer

`users.role` stays `admin | member`.

- `admin`: everything. Effective `admin` on every project and environment.
  Manages users, nodes, system, backup targets. Only instance admins create
  or raise environments to `high` priority.
- `member`: nothing until granted through project membership.

One extra per-user permission for members: `create_projects` (default off,
set by instance admins). Creating a project makes the creator that
project's `admin`. Instance admins always may create projects and also get
an explicit `admin` membership row on projects they create, so a later
demotion to member keeps their own projects.

Invariants kept from today: at least one instance admin must remain
(`ErrLastAdmin`), users cannot change their own instance role or delete
themselves, `skalid user set-role` and `skalid user reset-password` are the
lost-admin recovery paths (a forgotten password is reset from a server node
with `skali cluster reset-password`, optionally dropping a lost 2FA device;
there is no email-based reset by design)
(`skalid user delete` must go through `auth.DeleteUser` so it honors the
last-admin guard; today it bypasses it).

## Project level

Membership: `(project, user) -> role` on the same ladder (`read | deploy |
maintain | admin`; `none` is not a project role, a non-member simply has no
row). Non-members do not see the project: lists are filtered, direct access
answers 404, exactly like a project that does not exist. A colliding name
at project creation answers 409 as today.

The project role is the user's default role on every environment of the
project, and each step adds the project-level rights that are not an
environment:

| project role | default environment role | adds at project level |
|---|---|---|
| `read` | `read` | the project is visible; list environments (locked ones included); read definitions and the draft; members list; project-wide backups list filtered to environments with at least `read`; registry pull |
| `deploy` | `deploy` | submit definitions and write the draft, registry push: what a code-only deploy needs |
| `maintain` | `maintain` | create environments; the creator gets an explicit `admin` cell on the environment they created (members below project `admin` only; admins are admin by rule anyway), so they manage and delete their own test environments without a project admin |
| `admin` | `admin` | members and cells, project settings, delete project |

Deployer: a project role of `deploy` or higher, or any cell of `deploy` or
higher, however obtained. Deployers may submit definitions, write the draft,
push to the project's registry repositories, and drive artifact
verification and build heartbeats. This makes a `read` member with a
`deploy` cell on staging able to actually deploy there. The project role
counts even when every environment is capped below `deploy` or none exists
yet, so the first definition can land before the first environment;
definition versions are content-addressed and pushing an image changes
nothing that runs.

There is no "last project admin" invariant: instance admins are implicit
admins everywhere, so a project may end up with zero explicit admins.

## Cells, ceiling, effective role

Picture a project's access as a grid: one row per member, one column per
environment, each box the role that person has on that environment. Most
boxes are not stored; they are the member's project role repeated across
the columns. Two kinds of exceptions exist:

- A **cell** is one box filled in by hand: `(environment, user) -> role`,
  any step of the ladder including `none`. It overrides the project role
  for that one person on that one environment, up or down (`read` member
  with `maintain` on staging; `maintain` member with `none` on production).
  A cell needs a membership to hang off: setting one for a non-member
  answers 409, and removing the member drops their cells.
- The **ceiling** is one environment setting, `max_role`, that caps the role
  members inherit from their project role on that environment. Default
  `admin` (no cap). "Production is read-only for everyone unless named" is
  `max_role: read` once, instead of one cell per member. Cells are not
  capped; they are the way to name exceptions above the ceiling.

Effective role of a user on an environment, first match wins:

    1. instance admin                       -> admin
    2. a cell exists for (user, environment) -> the cell
    3. project role is admin                 -> admin   (project admins are never capped)
    4. otherwise                             -> min(project role, environment max_role)

Example:

                    staging     production   feat-x
    alice (admin)   admin       admin        admin
    bob (maintain)  maintain    read*        maintain
    carol (read)    read        read         deploy*

Starred boxes are cells. Bob on production is rule 2 (`read`), on staging
rule 4 (`maintain`, no cap). Carol on feat-x is rule 2, on staging rule 4.
If production's ceiling were `read` and bob had no cell there, rule 4 would
give him `read` as well. Every check the server makes ("is this at least
`deploy`?") is made against the effective role.

## Environment settings

Server-side, edited by environment admins unless noted:

- `max_role: none | read | deploy | maintain | admin` (default `admin`, see
  creation defaults): the ceiling above.
- `deploy_policy: direct | promote-only` (default `direct`) and
  `promote_from: [<environment names>]` (empty = any environment of the
  project): the protection policy.
- `priority: normal | high` (default `normal`). Creating with `high` or
  raising to `high` is instance admin only; lowering is environment admin.
- `backup: null | {schedule, retention_seconds, strategy}` (default `null`,
  automatic backups off): the automatic backup schedule. `schedule` is a
  five-field cron expression in UTC, `retention_seconds` (at least 60) is
  how long snapshots the schedule takes are kept (the newest is always
  kept), `strategy` is `complete`. Manual snapshots never expire. Set with
  `skali backup schedule set|remove` or the environment's settings in the
  Studio; `null` in a PATCH turns it off, an absent key leaves it alone.

Creation: project `maintain` and up create environments; the creator gets an
explicit `admin` cell. Implicit creation on first deploy (`skali deploy
--env feat-x`) follows the same rule and is always `normal`
priority. Creation defaults by priority: `normal` starts with `max_role:
admin` (open, a shared scratch environment); `high` starts with `max_role:
read` and the CLI and Studio suggest `promote-only`. Creation-time
defaults only; the settings are independent afterwards.

Deletion and teardown: environment `admin`, behind sudo mode and
confirmation as today.

## Protection policy

`deploy_policy: promote-only` means the running revision of the
environment only changes through:

- promote from an environment in `promote_from` (or any environment of the
  project when the list is empty); the promoter needs `read` on the source
  and `deploy` on the target. `promote_from` is consulted only under
  promote-only; a `direct` environment accepts promotions from any
  environment of the project;
- rollback to a revision of this environment (`PUT .../target`, `deploy`,
  no sudo). That includes revisions created before the environment became
  promote-only and revisions whose rollout failed and fell back; rollback
  re-targets what the environment already holds and is not policy-gated.
  One that drops a database, bucket, or volume the active revision
  declares still needs `allow_destructive`, as a destructive promotion
  does;
- a redeploy (`redeploy: true` on plan and open; the Studio's Redeploy
  button). It re-runs the environment's own active definition and
  artifacts with the current values, so like rollback it introduces no
  new code and is not policy-gated. The values it picks up were gated by
  `maintain` when they were stored;
- a restart (`POST .../applications/{key}/restart` for one application,
  `POST .../restart` for all of them; `deploy`, no sudo): it recreates
  application pods with exactly what is deployed;
- an explicit bypass (below).

A direct deploy, and a promotion from a source outside the list, are
refused with `403 environment_protected` and a message that names the way
in ("environment production is promote-only: promote with Skali deploy
--from staging --env production; environment admins may pass
--bypass-protection"). The check runs in plan as well as in open, so the
CLI refuses before anything is built (and, knowing the environment's
settings, before it even submits the definition). Values changes, restore,
backups, teardown, and delete are not policy-gated: the policy is about
untested code reaching the environment; those are configuration, data,
access, and the environment's existence, and have their own roles (restore
keeps the sudo it has as a maintain action). Exec and SQL sessions are the
exception: a shell or a SQL prompt can change what the policy protects, so
on a promote-only environment they need sudo mode on top of `maintain`; on
a direct environment `maintain` alone opens them. The deploy policy is the only "this is production" signal
the platform has; priority and names say nothing.

The policy applies to everyone including admins. Bypass: request field
`bypass_protection: true` (`skali deploy --bypass-protection`; `--force`
already means "restart even when nothing changed" and keeps that meaning).
The server consumes it only when the policy would otherwise refuse; on a
`direct` environment or an allowed promotion the flag is ignored, nothing
is checked, nothing is recorded. A consumed bypass requires environment
`admin` (project admins and instance admins included) and a fresh session
(sudo mode, `403 reauth_required` otherwise, the CLI reauths and retries
plan and open). It is recorded on the deployment and its run
(`bypass_protection`), shown under the plan and in the ready summary, by
`skali run list`, and by the Studio's run list and run panel.

## Lineage

The second protection guards against a deploy that silently drops what an
environment runs. Every direct deploy records the git commit its checkout
is at (`source` on the open, stored on the deployment and the run), and the
latest promoted deployment of the target revision names the commit the
environment runs (`GET /v1/environments/{id}/source`, read access). Before
it opens, the CLI compares its checkout with that commit and reports the
verdict as `lineage` (`base`, the commit compared with, and `relation`).

The environment setting `lineage` decides what happens, for direct deploys
only (promotions, redeploys, and rollbacks carry the commit of the revision
they run and are not checked):

- `enforce` (default): a relation that does not keep the running commit
  (`behind`, `diverged`, `unknown`, or `unverified`, which is also what an
  open without `lineage` counts as) is refused with `403 lineage_diverged`.
  The bypass is the same `bypass_protection` as above, under the same
  rules: environment `admin`, a fresh session, recorded on the run;
- `warn`: the deploy goes ahead and the CLI says what it drops;
- `off`: nothing is compared; sources are still recorded.

A `lineage.base` that is no longer the running commit answers
`409 lineage_changed`, so a verdict cannot outlive a deploy that landed in
between. An environment that runs no recorded commit (first deploy, or
everything so far came from outside git) passes. Changing the setting is
an environment settings change: environment `admin`, audited like the
others.

The check is advisory against a dishonest client: the CLI does the git work
and the server trusts its verdict. It stops accidents (a stale checkout, a
teammate's unpushed commit), not a deliberate bypass of the client.

## Priority

`priority: high` marks environments that must keep running when resources
are tight; `normal` environments yield. Only instance admins create or
raise environments to `high` because it is a cluster-wide resource decision,
not a project decision.

Priority drives three PriorityClasses in the system bundle, none the
global default, all with the default preemption policy:

| class | value | who carries it |
|---|---|---|
| `skali-critical` | 100000000 | Skali itself: skalid, the registry, the Studio, seaweed, the bootstrap database, and every managed CNPG cluster; preempts application pods |
| `skali-high` | 1000000 | application pods (Deployments and release Jobs) of `priority: high` environments |
| `skali-normal` | 0 | application pods of `priority: normal` environments; the rank of an unclassed pod, so introducing it changed nothing for existing workloads |

The scheduler preempts lower classes when a higher one cannot be placed,
and the kubelet evicts lower classes first under node pressure. The values
are immutable once the classes exist (a later change means delete and
recreate during converge), so they are final. Vendored operator pods (CNPG
controller, cert-manager) and the backup and restore Jobs stay unclassed.

The application class renders live from the environment row (like the
restart stamp, not part of the revision): `skali env set --priority`
re-renders the environment at once, the Deployments move onto the new
class, and their pods roll; the CLI and Studio say so. Priority also
selects the creation defaults above. Introducing the classes moved the
bundle hash, so every installation re-converges once at the upgrade (`skali
dev` by itself, production with `skali cluster upgrade`), and every pod
template that gained a class rolled once: all application Deployments,
skalid, registry, Studio, seaweed, and the CNPG clusters (rolling update;
a single-instance database sees a brief outage, the dev all-in-one seaweed
Deployment is `Recreate` and blinks).

Later, under the roadmap's resource item and referencing this field:
request and limit defaults per priority, an optional cluster-wide cap on
normal-priority consumption via a priority-scoped ResourceQuota, database
placement (high on the production pool, normal on the shared pool), and a
graceful scale-down controller if preemption proves too blunt. Priority
does not imply protection; that is an explicit setting.

## Who may do what

Legend: IA instance admin; P:x project role x or higher; E:x effective
role x or higher on the environment in question; D deployer; S sudo mode.

| action | who |
|---|---|
| create project | IA, or member with `create_projects` (creator becomes P:admin) |
| list projects | memberships only (IA: all) |
| read project, definitions, draft, members list, environment list | P:read |
| update project settings, delete project (S) | P:admin |
| manage members and cells (S) | P:admin (cells of one environment also E:admin) |
| submit definition, write draft, registry push, artifact verify, build heartbeat | D |
| registry pull | P:read |
| create environment (`normal`) | P:maintain |
| create or raise environment to `high` (S) | IA |
| environment settings: ceiling, protection, backup schedule, lower priority (S) | E:admin |
| delete, teardown (S) | E:admin |
| status, deployments, revisions, runs, run logs, runtime logs, value names, connection info, backups list, settings, access list | E:read |
| promote into, rollback, restart, redeploy, run cancel, route probe, backup create, direct deploy with unchanged definition | E:deploy |
| direct deploy with definition changes, values set/prune, restore (S), accept an incomplete restore's data (S), snapshot delete (S; project admin for snapshots of environments that no longer exist) | E:maintain |
| exec and SQL sessions (S on promote-only environments), resolved application environment (S), credential reveal (S), credential rotation (S) | E:maintain |
| bypass protection (S) | E:admin |
| user management writes, nodes, system observation, backup target (S for writes) | IA |
| user directory (trimmed for non-admins), own account, sessions, 2FA, `/system/meta`, `/auth/session` | any authenticated user |

## Route classification

Every route carries exactly one classification and a router-walk test fails
on any route without one, so a route added later cannot be open by
accident. Error semantics: non-member of the project answers 404
`not_found`; a locked environment or an insufficient role answers 403
`forbidden` with a message naming the required role ("maintain on
environment production required: this deploy changes the definition");
protection answers 403 `environment_protected`, the lineage check 403
`lineage_diverged`; a bypass without a fresh session answers 403
`reauth_required`.

Public (no session): `GET /healthz`, `GET /.well-known/skali-edge` (the
edge identity the reconciler probes route domains for, answered on every
hostname ahead of tenant routes), `GET /openapi.yaml`, `GET /token`
(registry realm, Basic auth per request as today), `POST /auth/login`,
`POST /auth/2fa/verify`, `POST /auth/device/requests` and
`POST /auth/device/token` (the CLI side of browser device authorization;
the poll answer carries the bearer token, so the Studio never proxies
them). Public is not the same as version-free: every route under `/v1`,
these included, refuses a released CLI of another version with
`cli_version_mismatch` (docs/versioning.md); only `GET /healthz` and
`GET /.well-known/skali-edge` answer any CLI, because a stale CLI
dispatches to the cluster's release before it logs in and the daemon
probes its own edge through public domains.

Authenticated, self: `POST /auth/logout`, `POST /auth/reauth`,
`GET /auth/session`, `GET /auth/sessions`, `DELETE /auth/sessions/{id}`,
`POST /auth/2fa/confirm`, `GET /system/meta`,
`POST /auth/device/requests/reauth` (bound to the calling session, so it
runs outside the gate it exists to satisfy),
`GET /auth/device/codes/{user_code}`,
`POST /auth/device/codes/{user_code}/deny`; sudo: `POST /auth/password`,
`POST /auth/2fa/enable`, `POST /auth/2fa/disable`,
`POST /auth/2fa/backup-codes`,
`POST /auth/device/codes/{user_code}/approve` (approving hands a terminal
a session or a fresh sudo window, so the browser proves identity first).

Browser device authorization is how the CLI logs in and confirms sudo
without typing a password into the terminal: `skali remote add` (and any
sudo-gated command whose session has aged) opens a request, prints the
user code, opens `/auth/device?code=...` in the browser, and polls with
the device code. The signed-in Studio shows who is asking and approves
or denies; approval of a login request mints a session for the approver on
the CLI's next poll, approval of a reauth request re-stamps the CLI
session it is bound to (only that session's owner may approve, and the
Studio's own reauth checkpoint runs first). Requests live ten minutes,
answer once, and are swept afterwards. Non-interactive runs, `--no-browser`,
and `SKALI_NO_BROWSER=1` keep the typed prompts; two-factor accounts keep
the six-digit code prompt as the direct path.

Instance admin: `GET /nodes`, `GET /system/observation` (both member-readable
today, the Studio only hides them), `GET /users`; sudo: `POST /users`,
`PATCH /users/{id}` (gains `create_projects`), `DELETE /users/{id}`,
`POST /users/{id}/password`, `PUT|DELETE /system/backup-target`,
`PUT /system/database-pools/{name}/settings`,
`PUT /system/object-storage/settings` (`GET /system/backup-target`,
`GET /system/database-pools`, `GET /system/database-pools/{name}`,
`GET /system/database-pools/{name}/metrics`, `GET /system/object-storage`
and `GET /system/object-storage/buckets` are plain admin reads; the backup target
read never returns its secret).

Project scoped:

| route | requirement |
|---|---|
| `POST /projects` | IA or `create_projects` |
| `GET /projects` | filtered to memberships |
| `GET /projects/{id}` | P:read |
| `PATCH /projects/{id}` | P:admin |
| `DELETE /projects/{id}` (S) | P:admin |
| `GET /projects/{id}/draft` | P:read |
| `PUT /projects/{id}/draft`, `POST /projects/{id}/definitions` | D |
| `POST /projects/{id}/environments` | P:maintain; `priority: high` IA |
| `GET /projects/{id}/environments` | P:read; locked environments carry only id, name, `access: none` |
| `GET /projects/{id}/backups` | P:read; filtered to environments with E:read; snapshots of environments the control plane no longer has are shown to P:admin only |
| `GET /projects/{id}/members` (new) | P:read |
| `PUT|DELETE /projects/{id}/members/{user}` (new, S) | P:admin |
| `POST /artifacts/{id}/verify`, `POST /builds/{id}/heartbeat` | D of the owning project (an artifact or build without one is instance-admin only) |

Environment scoped (runs, steps, deployments, and revisions resolve to
their environment first):

| route | requirement |
|---|---|
| `GET /environments/{id}` | P:read; locked answers the minimal shape (id, name, project, `access: none`) |
| `PATCH /environments/{id}` (settings incl. `backup`, S) | E:admin; `priority: high` IA |
| `GET /environments/{id}/access` (new) | E:read |
| `PUT|DELETE /environments/{id}/access/{user}` (new, S) | E:admin |
| `DELETE /environments/{id}`, `POST .../teardown` (S) | E:admin |
| `GET .../values` | E:read |
| `PUT .../values`, `DELETE .../values/{name}` | E:maintain |
| `GET .../revisions`, `GET /revisions/{id}`, `GET .../target` | E:read |
| `PUT .../target` (rollback) | E:deploy (allowed under promote-only) |
| `GET .../source` (the running commit and lineage mode) | E:read |
| `POST .../plan`, `POST .../deployments` | E:deploy when the definition is unchanged or for a promotion, E:maintain when it changes, is the first, stages values (`candidate_id`), or prunes values; plus policy, lineage, and bypass rules; promote needs E:read on the source (a source outside the project answers 404); refused before any preview work |
| `GET /deployments/{id}` | E:read |
| `POST /deployments/{id}/complete`, `.../fail` | E:deploy |
| `POST /runs/{id}/cancel` | E:deploy |
| `POST .../routes/probe` (new) | E:deploy; a domain that answers here triggers a fresh certificate issuance |
| `POST /runs/{id}/steps`, `PATCH /steps/{id}`, `PUT /steps/{id}/build-insights` | E:deploy, plus today's actor rule and artifacts-subtree rule |
| `GET .../status`, `.../status/stream` | E:read |
| `GET .../runs`, `.../runs/stream`, `GET /runs/{id}`, `.../stream`, `GET /steps/{id}/logs`, `.../stream`, `GET /steps/{id}/build-insights` | E:read (a run outside any environment is instance-admin only) |
| `GET .../logs/stream` (runtime logs) | E:read |
| `GET .../exec` (S when promote-only) | E:maintain |
| `GET .../databases/{key}/sql` (S when promote-only) | E:maintain |
| `GET .../databases/{key}/connection`, `.../buckets/{key}/connection` | E:read |
| `POST .../credentials/reveal` (S) | E:maintain |
| `POST .../databases/{key}/credentials/rotate`, `.../buckets/{key}/credentials/rotate` (S) | E:maintain |
| `GET .../applications/{key}/environment` (S) | E:maintain |
| `POST .../backups` | E:deploy |
| `GET .../backups` | E:read |
| `POST .../restore` (S) | E:maintain on the target, E:read on the snapshot's environment (a source the control plane no longer has is nobody's to protect) |
| `POST .../restore/accept` (S) | E:maintain |

## Registry token scope

`userActions` becomes access-aware: `skali/<project>/<app>` grants push and
pull to deployers of the project, pull only to other members, nothing to
non-members (the repository does not exist for them). `cache/...` grants
push and pull to anyone who is a deployer somewhere, nothing otherwise. The
`skali-node` pull credential is unchanged.

## What the API tells clients

So the CLI and Studio can hint, disable, and explain without extra calls,
and so `skali` can refuse before doing work:

- `GET /auth/session` gains `create_projects`.
- Project payloads gain `access: {role, environments: {name: role}}` for
  the caller, with effective roles (instance admins report `admin`
  everywhere); locked environments appear with `none`.
- Environment payloads gain `access: <effective role>` and `settings:
  {max_role, deploy_policy, promote_from, priority}`.
- The members listing renders the grid: each member carries
  `instance_admin` and `environments: {name: {role, cell}}`, the effective
  role per environment computed by the same `Effective` that gates
  requests, with the explicit cell (null when inherited). Only environments
  the caller may read appear, so neither client re-implements the rules
  (and the CLI binary stays free of the database packages).
- `GET /users?q=` is the user directory, readable by any authenticated
  user so project admins can find who to add as a member; `q` filters by
  an email or name substring. Non-admins get only id, email, name, and
  role; the account fields (`create_projects`, 2FA, timestamps) and every
  user write stay instance-admin.
- Plan and open responses report `required_role` (`deploy` or `maintain`,
  from whether the definition changed) and `bypass_protection` (whether
  the request consumed the bypass). The policy verdict itself is the `403
  environment_protected` message naming the allowed sources and the
  bypass; clients already hold the environment's `settings` and `access`,
  so `skali deploy` refuses before submitting anything and the Studio
  explains without a call.
- Runs and deployments carry the actor and `bypass_protection`.
- Environment `settings` carry `backup` (`null` or the schedule), so the
  Studio's Backups tab and `skali env list` show which environments are
  backed up automatically without another call.

## Management surfaces

API first; then CLI and Studio, both thin over the same routes.

CLI (settled 2026-08-19): one ladder, one verb set, the level picked by
`--env`:

- `skali access list` prints the grid (members as rows, environments as
  columns, `*` marks an explicit per-environment role, `-` an environment
  the caller may not read, `(locked)` in its header).
- `skali access set <user> <role> [--env ENV]` sets the project
  role (read..admin; adds the membership) or, with `--env`, the
  explicit role on that environment (none..admin; the user must already be
  a member, the 409 prints the hint). `<user>` is an email or a user id.
- `skali access remove <user> [--env ENV]` removes the membership
  (confirmed, `--yes` to skip; the cells go with it) or only the explicit
  role on one environment.
- `skali env list|create|set|stop|remove`: `list` shows state, access,
  priority, policy, ceiling, creation time (locked rows show `locked`);
  `create <name> [--priority high]`; `set [--env ENV] --max-role
  --deploy-policy --promote-from a,b|any --priority`; `stop <name>` takes the
  workloads down and keeps the data (confirmed); `remove <name>` is the purge
  teardown behind a typed confirmation (the raw DELETE leaves cluster state
  orphaned and has no command). Both follow their run; `--detach` skips that.
- `skali project remove [project]`: project admin, recent login, typed
  confirmation; purges every environment and the project goes with the last.
- All take `--project` (default: the checkout's binding or manifest) and
  `--remote`. Sudo-gated writes confirm the password (or the second factor)
  when the login has aged; on a pipe the answer is read from stdin, so
  scripts work.
- `skali deploy` / `plan` / `deploy --from` consult the environment's
  `access` and `settings` before any work: below `deploy` they refuse at
  once; below `maintain` an explicit `--env-file` or `--prune-values` is
  refused with the required role and a remembered or discovered env file is
  skipped (`values  stored (deploy role cannot stage values)`), so a
  deploy-role user deploys code with the stored values; under promote-only a direct
  deploy or a promotion from an unlisted source is refused with the promote
  command, and `--bypass-protection` below environment admin with the role.
  With the bypass, plan and open reauthenticate once when the login has
  aged, the plan prints "protection bypassed: environment X is
  promote-only (recorded on the run)", and the ready summary leads with
  "protection bypassed". `skali run list` marks such runs; `skali env set
  --priority` notes the class the application pods roll onto. The plan
  output names the role the server required. Interactive first-deploy
  environment creation stays, always `normal` priority.
- `skalid user create --create-projects` seeds a member who may create
  projects; `skali remote status` shows the instance role and the flag.
- `skali dev` is unaffected: the local platform's admin is an instance
  admin.

Studio (settled 2026-08-19): the users page's create and edit modals carry
the `create_projects` toggle (members only; the list marks them); project
settings gain a Members tab with the grid, editable inline by project admins
(role pickers per membership and per cell, "inherit" drops a cell, add by
email, remove with confirmation); the Environments card shows the caller's
role, `locked` / `protected` / `high` pills, and an inline settings form per
environment (ceiling, deploy policy, promotion sources, priority with `high`
for instance admins only, and the note that a priority change rolls the
application pods); the run list and the run panel mark a bypassed
protection; the environment dropdown lists locked
environments disabled with a lock icon and marks protected and high ones;
the default environment prefers an unlocked one; a locked environment's
operational pages show a lock state while settings stay reachable; New
project, New environment, display name, delete project, stop and delete
environment, rollback,
values, credential reveal, and credential rotation follow `access`
(disabled with the required role as title); nodes, system, and users answer 403 to members server-side.
Sudo-gated writes run from pages, never from inside a modal, because the
reauth prompt needs the single modal slot.

## Journal and audit

Runs and deployments record the actor (as today) and `bypass_protection`.
Membership, cell, and environment-settings changes are logged as structured
events (slog) with actor, target, before, after; a durable audit table is
deferred until something needs to read it.

## Schema

- `project_members(project_id, user_id, role, created_at, updated_at)`,
  primary key `(project_id, user_id)`, cascades from both; `role` checked
  against `read | deploy | maintain | admin`.
- `environment_access(environment_id, project_id, user_id, role,
  created_at, updated_at)`, primary key `(environment_id, user_id)`;
  composite foreign keys to `environments(id, project_id)` and to
  `project_members(project_id, user_id)`, both cascading, so a cell can
  only reference an environment of the project whose membership it
  extends and leaves with the member; `role` checked against `none | read
  | deploy | maintain | admin`.
- `environments`: `max_role` (default `admin`), `deploy_policy` (default
  `direct`), `promote_from` (text array, default empty), `priority`
  (default `normal`), all `CHECK`-constrained.
- `users.create_projects` boolean default false.
- Bootstrap unchanged: `skalid user create --role admin`.

Project membership and environment access are part of the
`v0.1.0-alpha.1` schema baseline. New `member` users hold no project access
until membership is granted; creating an account does not make it an admin.

## Enforcement shape

One resolver in `internal/authz`: `Project(ctx, user, projectID)` reads the
membership, the project's environments with their settings, and the user's
cells (three reads however many projects are asked for; `All` does the
same for every visible project) and returns a grant: the project role, the
effective role per environment, and the derived predicates (deployer, may
create environments). Instance admin short-circuits. The meaning of a role
is code (`authz.Effective`), never data.

Every `/v1` route is registered in `internal/api/router.go` through
`access.route` with exactly one route class (`project:read`,
`environment:deploy`, `run:read`, `artifact:deployer`, ...). The class
installs the scope middleware that parses the id, loads the addressed
entity (environment-owned entities resolve to their environment first),
resolves the grant, and answers 404 (unknown or not visible) or 403 (role
too low, message naming the role) before the handler runs; on success the
grant and the loaded row ride on the request context. Handlers refine
where one route needs more than a minimum role: plan and open compare the
submitted definition version with the active revision's, environment
creation checks `priority: high` against the instance role, project
creation checks `create_projects`. The router-walk test asserts every
registered route carries a class, and the access matrix test probes every
route with one fixture per rung. `RequireAdmin` and `RequireFresh` stay
for instance routes and sudo; the access middleware sits inside the sudo
groups, so a stale session answers `reauth_required` before 404 or 403
(nothing leaks: the caller still has to prove identity to learn more).
The registry token realm asks the same resolver.

## Testing

Resolver unit tests over the effective-role rules; router-walk test
asserting every route is classified; an access matrix test probing every
route with one fixture per rung (non-member 404, locked 403, one step
below 403 naming the role, allowed not refused); handler tests for locked
listings, filtered lists, members and cells, creation defaults, the
deploy/maintain boundary on plan and open, the members grid; registry scope
tests; CLI unit tests over a fake installation (grid rendering, membership
versus cell routing, confirmations, the settings patch, purge, reauth once
with the password on stdin and the second factor, the staging policy); the
dev e2e member scenario `TestDevAccess` (a member created in-cluster and
logged in under a second remote, project `read` plus a `deploy` cell on
staging, code-only deploy allowed, env file and definition change refused
with the required role, local locked by the ceiling and then by a `none`
cell, environment creation by `maintain` with the creator administering,
changing, and purging it; then protection: promote-only refusing a direct
deploy before any build and a promotion from a locked source, an allowed
promotion, the bypass refused below admin and consumed by the instance
admin with the run marked; then priority: the three classes present,
skalid on the critical one, application Deployments on normal, and an
environment raised to high rolling onto the high class). The protection
policy also has an API test (refusals in plan and open, allowed and
disallowed sources, the empty list, the bypass needing admin and a fresh
session and landing on deployment and run, the flag ignored where the
policy would not refuse, rollback open), bundle goldens pin the classes
and the critical class on every bundle pod, and render goldens pin the
application class. Studio checks are svelte-check, build, and SSR smoke
(403 on nodes/system/users for members); there is no Studio test harness.

## Deferred on purpose

API and CI tokens (memberships are keyed by user id, a token becomes a
subject later without schema changes to the access model); teams or groups;
a durable audit table; approvals or required reviewers; the priority
mechanism beyond PriorityClasses (request defaults, quotas, database
placement, graceful scale-down); per-service permissions; OIDC group
mapping.

## Worked examples

- Sysadmin: instance admin. Sees and does everything, still cannot deploy
  directly into a promote-only production without `--bypass-protection` and
  a fresh session, and the run says so.
- Programmer on a customer site: project `maintain`; production has
  `max_role: read` and `promote-only` from staging. They maintain staging,
  create feature environments (admin on those), read production, and cannot
  put untested code there. Give them a `deploy` cell on production and they
  promote; they still cannot deploy directly or touch production values.
- Release manager: project `read` plus a `deploy` cell on production. They
  promote the tested staging revision to production and roll back, and
  change nothing else.
- Log watcher: project `read` plus a `none` cell on production. Production
  shows up locked in their list; its contents answer 403.
- Internal-tools colleague: `create_projects` on, `admin` of their own
  projects, member nowhere else. Their environments are `normal` priority
  and yield to production; they cannot raise them.

## Workload trust boundary

These roles govern Skali API operations. Network isolation between environments
is automatic and not role-based (see [security boundaries](security.md)); the
roles do not sandbox hostile containers. Deploy access lets someone run code on
the shared cluster; grant it only to trusted people.
