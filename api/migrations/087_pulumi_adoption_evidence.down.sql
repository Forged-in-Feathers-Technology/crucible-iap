ALTER TABLE runs DROP COLUMN IF EXISTS pulumi_blocked_at;

DELETE FROM pulumi_adoption_requests WHERE legacy_key IS NULL;
ALTER TABLE pulumi_adoption_requests
    DROP COLUMN IF EXISTS outcome,
    DROP COLUMN IF EXISTS candidate_evidence,
    DROP COLUMN IF EXISTS resolved_candidate,
    DROP COLUMN IF EXISTS expected_revision,
    DROP COLUMN IF EXISTS expected_history_at,
    DROP COLUMN IF EXISTS expected_start_empty_at,
    DROP COLUMN IF EXISTS expected_external_backend_at,
    DROP COLUMN IF EXISTS expected_backend_confirmed_at;
ALTER TABLE pulumi_adoption_requests ALTER COLUMN legacy_key SET NOT NULL;
