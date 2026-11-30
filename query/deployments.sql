-- name: CreateDeployment :one
INSERT INTO deployments (
    id, project_id, environment_id, definition_version_id,
    candidate_id, run_id, actor, build_executor, actions, restart,
    local_applications, prune_values, bypass_protection, from_environment_id,
    source
)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15)
RETURNING *;

-- name: GetDeploymentByID :one
SELECT * FROM deployments WHERE id = $1;

-- Row lock so status transitions are guarded under the lifecycle machine.
-- name: GetPreparingDeploymentForEnvironment :one
SELECT * FROM deployments WHERE environment_id = $1 AND status = 'preparing';

-- MoveDeployment applies one status change of a deployment in one
-- statement, only from one of from_statuses, which the deploy service
-- derives from its lifecycle machine, and records the revision the
-- deployment produced when one is given. No row returns when the deployment
-- is missing or its status refuses the change.
-- name: MoveDeployment :one
UPDATE deployments
SET status = sqlc.arg(status)::text,
    revision_id = COALESCE(sqlc.narg(revision_id)::uuid, revision_id),
    updated_at = now()
WHERE id = sqlc.arg(id)::uuid AND status = ANY(sqlc.arg(from_statuses)::text[])
RETURNING id;

-- name: SetDeploymentActions :exec
UPDATE deployments SET actions = $2, updated_at = now() WHERE id = $1;

-- name: ListDeploymentsForEnvironment :many
SELECT * FROM deployments
WHERE environment_id = $1
ORDER BY created_at DESC
LIMIT $2;

-- name: GetDeploymentByRunID :one
SELECT * FROM deployments WHERE run_id = $1;

-- Liveness of the artifact window: build heartbeats and artifact
-- verifications touch the row so the sweeper only fails deployments whose
-- client has actually gone quiet.
-- name: TouchDeployment :execrows
UPDATE deployments SET updated_at = now() WHERE id = $1 AND status = 'preparing';

-- name: ListStalePreparingDeployments :many
SELECT * FROM deployments WHERE status = 'preparing' AND updated_at < $1;

-- Boot recovery: preparing deployments whose completion the daemon owned
-- when it died. The artifacts step succeeds only when Complete closes the
-- client's window, after which no client ever touches the row again.
-- name: ListServerOwnedPreparingDeployments :many
SELECT deployments.* FROM deployments
JOIN steps ON steps.run_id = deployments.run_id
WHERE deployments.status = 'preparing'
  AND steps.key = 'artifacts'
  AND steps.status = 'succeeded'
ORDER BY deployments.created_at;

-- The environment each source was last promoted to, one row per source.
-- Any promotion attempt counts: even a failed run states where the team
-- routes this source.
-- name: LastPromotionTargets :many
SELECT DISTINCT ON (from_environment_id)
    from_environment_id, environment_id
FROM deployments
WHERE project_id = $1 AND from_environment_id IS NOT NULL
ORDER BY from_environment_id, created_at DESC;

-- The source and deployer of the latest promoted deployment of a revision:
-- what commit the revision was last deployed from. A revision dedupes per
-- environment, so a forced redeploy of the same content from a newer
-- commit takes over. No row when no deployment promoted the revision.
-- name: GetRevisionDeploymentSource :one
SELECT source, actor, updated_at FROM deployments
WHERE revision_id = $1 AND status = 'promoted'
ORDER BY updated_at DESC
LIMIT 1;
