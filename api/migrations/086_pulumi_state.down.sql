ALTER TABLE stacks DROP COLUMN IF EXISTS pulumi_backend_confirmed_at;
ALTER TABLE stacks DROP COLUMN IF EXISTS pulumi_external_backend_at;
ALTER TABLE stacks DROP COLUMN IF EXISTS pulumi_start_empty_at;
ALTER TABLE runs DROP COLUMN IF EXISTS pulumi_preview_revision;

DROP TABLE IF EXISTS pulumi_adoption_requests;
DROP TABLE IF EXISTS pulumi_updates;
DROP TABLE IF EXISTS pulumi_states;
