-- +goose Up

-- The git commit a deployment was built from, as the deploying CLI read
-- its checkout: commit, tree, branch, subject, and whether the working
-- tree had uncommitted changes or the commit was on no remote. A promotion
-- or redeploy copies the source of the revision it re-runs. NULL for a
-- checkout outside git, for skali dev, and for deployments from before the
-- column existed. The latest promoted deployment of the target revision
-- names the commit an environment runs, which the next deploy's lineage
-- check compares with its own checkout.
ALTER TABLE deployments ADD COLUMN source JSONB;
CREATE INDEX deployments_revision_id_idx ON deployments (revision_id) WHERE status = 'promoted';

-- How a direct deploy is held to the commit the environment runs:
-- enforce refuses a deploy whose checkout does not contain that commit
-- unless an environment admin passes --bypass-protection, warn only says
-- so, off skips the check. Every environment starts enforcing.
ALTER TABLE environments ADD COLUMN lineage TEXT NOT NULL DEFAULT 'enforce'
    CHECK (lineage IN ('enforce', 'warn', 'off'));

-- +goose Down
ALTER TABLE environments DROP COLUMN lineage;
DROP INDEX deployments_revision_id_idx;
ALTER TABLE deployments DROP COLUMN source;
