-- Backend transitions and per-run dispatch records for Pulumi stacks. External
-- URLs are never stored here, only fingerprints.
ALTER TABLE stacks
    ADD COLUMN IF NOT EXISTS pulumi_backend_mode TEXT CHECK (pulumi_backend_mode IN ('managed', 'external')),
    ADD COLUMN IF NOT EXISTS pulumi_backend_fingerprint TEXT,
    ADD COLUMN IF NOT EXISTS pulumi_backend_epoch BIGINT NOT NULL DEFAULT 0,
    ADD COLUMN IF NOT EXISTS pulumi_approved_mode TEXT CHECK (pulumi_approved_mode IN ('managed', 'external')),
    ADD COLUMN IF NOT EXISTS pulumi_approved_fingerprint TEXT,
    ADD COLUMN IF NOT EXISTS pulumi_approved_revision BIGINT,
    ADD COLUMN IF NOT EXISTS pulumi_approved_epoch BIGINT,
    ADD COLUMN IF NOT EXISTS pulumi_start_empty_request_id UUID;

CREATE TABLE IF NOT EXISTS pulumi_backend_switch_requests (
    id UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    stack_id UUID NOT NULL UNIQUE REFERENCES stacks(id) ON DELETE CASCADE,
    requested_by_run_id UUID REFERENCES runs(id) ON DELETE SET NULL,
    target_mode TEXT NOT NULL CHECK (target_mode IN ('managed', 'external')),
    target_fingerprint TEXT,
    source_epoch BIGINT NOT NULL,
    expected_revision BIGINT NOT NULL, -- -1 when there is no managed state
    created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

ALTER TABLE runs
    ADD COLUMN IF NOT EXISTS pulumi_dispatch_mode TEXT CHECK (pulumi_dispatch_mode IN ('managed', 'external')),
    ADD COLUMN IF NOT EXISTS pulumi_dispatch_fingerprint TEXT,
    ADD COLUMN IF NOT EXISTS pulumi_dispatch_epoch BIGINT,
    ADD COLUMN IF NOT EXISTS pulumi_dispatch_expires_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS pulumi_dispatch_finished_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS pulumi_custom_stack_name BOOLEAN;
