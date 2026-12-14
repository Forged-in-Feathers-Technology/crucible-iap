-- Keep managed Pulumi checkpoints behind the job-scoped API. Retain the
-- checkpoint after deleting its stack, just as with existing state objects.
CREATE TABLE IF NOT EXISTS pulumi_states (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    stack_id UUID UNIQUE REFERENCES stacks(id) ON DELETE SET NULL,
    former_stack_id UUID NOT NULL,
    org_id UUID NOT NULL REFERENCES organizations(id) ON DELETE CASCADE,
    project TEXT NOT NULL,
    name TEXT NOT NULL,
    deployment BYTEA,
    revision BIGINT NOT NULL DEFAULT 0,
    resource_count INT NOT NULL DEFAULT 0,
    pending_ops INT NOT NULL DEFAULT 0,
    lease_epoch BIGINT NOT NULL DEFAULT 0,
    invalid_checkpoint_at TIMESTAMPTZ,
    source TEXT NOT NULL DEFAULT 'run' CHECK (source IN ('run', 'adopted', 'uploaded')),
    adopted_from TEXT UNIQUE,
    adopted_at TIMESTAMPTZ,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

CREATE TABLE IF NOT EXISTS pulumi_updates (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    stack_id UUID NOT NULL REFERENCES stacks(id) ON DELETE CASCADE,
    run_id UUID NOT NULL REFERENCES runs(id) ON DELETE CASCADE,
    kind TEXT NOT NULL CHECK (kind IN ('preview', 'update', 'destroy')),
    dry_run BOOLEAN NOT NULL,
    epoch BIGINT,
    lease_hash BYTEA UNIQUE,
    lease_expires_at TIMESTAMPTZ,
    token_expires_at TIMESTAMPTZ NOT NULL,
    status TEXT,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    started_at TIMESTAMPTZ,
    completed_at TIMESTAMPTZ
);

CREATE INDEX IF NOT EXISTS pulumi_updates_open_stack_idx ON pulumi_updates(stack_id) WHERE completed_at IS NULL;
CREATE INDEX IF NOT EXISTS pulumi_updates_run_idx ON pulumi_updates(run_id);

CREATE TABLE IF NOT EXISTS pulumi_adoption_requests (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    stack_id UUID NOT NULL REFERENCES stacks(id) ON DELETE CASCADE,
    org_id UUID NOT NULL,
    project TEXT NOT NULL,
    name TEXT NOT NULL,
    legacy_key TEXT NOT NULL,
    reason TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    resolved_at TIMESTAMPTZ,
    resolved_by UUID REFERENCES users(id) ON DELETE SET NULL,
    resolution TEXT CHECK (resolution IN ('adopted', 'dismissed'))
);

CREATE UNIQUE INDEX IF NOT EXISTS pulumi_adoption_requests_pending_idx
    ON pulumi_adoption_requests(stack_id) WHERE resolved_at IS NULL;

ALTER TABLE runs ADD COLUMN IF NOT EXISTS pulumi_preview_revision BIGINT;
ALTER TABLE stacks ADD COLUMN IF NOT EXISTS pulumi_start_empty_at TIMESTAMPTZ;
ALTER TABLE stacks ADD COLUMN IF NOT EXISTS pulumi_external_backend_at TIMESTAMPTZ;
ALTER TABLE stacks ADD COLUMN IF NOT EXISTS pulumi_backend_confirmed_at TIMESTAMPTZ;
