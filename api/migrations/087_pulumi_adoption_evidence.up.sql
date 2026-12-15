-- Review evidence for legacy Pulumi adoption. An operator confirms exactly what
-- the blocked run examined; candidate_evidence holds metadata, never state.
ALTER TABLE pulumi_adoption_requests ALTER COLUMN legacy_key DROP NOT NULL;
ALTER TABLE pulumi_adoption_requests
    ADD COLUMN IF NOT EXISTS outcome TEXT NOT NULL DEFAULT 'review_required'
        CHECK (outcome IN ('review_required', 'missing_history', 'corrupt', 'unavailable')),
    ADD COLUMN IF NOT EXISTS candidate_evidence JSONB NOT NULL DEFAULT '{}',
    ADD COLUMN IF NOT EXISTS resolved_candidate TEXT,
    ADD COLUMN IF NOT EXISTS expected_revision BIGINT,
    ADD COLUMN IF NOT EXISTS expected_history_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS expected_start_empty_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS expected_external_backend_at TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS expected_backend_confirmed_at TIMESTAMPTZ;

-- A run refused by the legacy guard never reached state, so it is not history.
ALTER TABLE runs ADD COLUMN IF NOT EXISTS pulumi_blocked_at TIMESTAMPTZ;
