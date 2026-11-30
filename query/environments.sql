-- name: CreateEnvironment :one
INSERT INTO environments (id, project_id, name, max_role, priority, backup_namespace)
VALUES (sqlc.arg(id)::uuid, sqlc.arg(project_id), sqlc.arg(name), sqlc.arg(max_role), sqlc.arg(priority), sqlc.arg(id)::uuid::text)
RETURNING *;

-- name: GetEnvironmentByID :one
SELECT * FROM environments WHERE id = $1;

-- name: GetEnvironmentNameOwner :one
SELECT * FROM environments
WHERE project_id = $1 AND (name = $2 OR $2 = ANY(previous_names));

-- name: RenameEnvironment :one
UPDATE environments
SET previous_names = array_remove(array_append(previous_names, name), $2),
    name = $2,
    backup_namespace = CASE WHEN backup_namespace = '' THEN name ELSE backup_namespace END,
    updated_at = now()
WHERE id = $1
RETURNING *;

-- name: RenamePromotionSources :exec
UPDATE environments SET promote_from = array_replace(promote_from, $2::text, $3::text), updated_at = now()
WHERE project_id = $1 AND $2::text = ANY(promote_from);

-- name: ListEnvironments :many
SELECT * FROM environments WHERE project_id = $1 ORDER BY name;

-- Environments of several projects at once, for the per-user access grant.
-- name: ListEnvironmentsForProjects :many
SELECT * FROM environments WHERE project_id = ANY(@project_ids::uuid[]) ORDER BY project_id, name;

-- name: UpdateEnvironmentSettings :one
UPDATE environments
SET max_role = $2, deploy_policy = $3, promote_from = $4, priority = $5,
    backup_schedule = $6, backup_retention_seconds = $7, backup_strategy = $8,
    lineage = $9, updated_at = now()
WHERE id = $1
RETURNING *;

-- Every environment joined with its target pointer state and revision
-- pointers, for the project list summary (one query across all projects,
-- not one per project). The checksums ride along so list consumers never
-- load a revision to name it; the priority lets a listing lead with its
-- high-priority environments. The pointer's updated_at dates the
-- environment's last rollout activity.
-- name: ListEnvironmentsWithTargets :many
SELECT e.id, e.project_id, e.name, e.priority, t.state,
       t.target_revision_id, tr.checksum AS target_checksum,
       t.active_revision_id, ar.checksum AS active_checksum,
       t.updated_at AS target_updated_at
FROM environments e
JOIN environment_targets t ON t.environment_id = e.id
LEFT JOIN revisions tr ON tr.id = t.target_revision_id
LEFT JOIN revisions ar ON ar.id = t.active_revision_id
ORDER BY e.project_id, e.name;

-- One project's environments with their target pointer state, for the
-- environments listing's summary (one query per project, never one per
-- environment).
-- name: ListProjectEnvironmentStates :many
SELECT e.id, t.state
FROM environments e
JOIN environment_targets t ON t.environment_id = e.id
WHERE e.project_id = $1
ORDER BY e.name;

-- name: DeleteEnvironmentByID :execrows
DELETE FROM environments WHERE id = $1;

-- Environments the backup scheduler considers: active with a converged
-- revision to snapshot, with their backup setting.
-- name: ListActiveEnvironmentRevisions :many
SELECT e.id AS environment_id, e.project_id, e.name, t.active_revision_id,
       e.backup_schedule, e.backup_retention_seconds, e.backup_strategy
FROM environments e
JOIN environment_targets t ON t.environment_id = e.id
WHERE t.state = 'active' AND t.active_revision_id IS NOT NULL
ORDER BY e.project_id, e.name;

-- name: CountEnvironmentBackupSchedules :one
-- How many environments exist and how many back up on a schedule.
SELECT count(*)::bigint AS environments,
       count(*) FILTER (WHERE backup_schedule <> '')::bigint AS scheduled
FROM environments;
