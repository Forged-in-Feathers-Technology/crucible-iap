ALTER TABLE runs
    DROP COLUMN IF EXISTS pulumi_dispatch_mode,
    DROP COLUMN IF EXISTS pulumi_dispatch_fingerprint,
    DROP COLUMN IF EXISTS pulumi_dispatch_epoch,
    DROP COLUMN IF EXISTS pulumi_dispatch_expires_at,
    DROP COLUMN IF EXISTS pulumi_dispatch_finished_at,
    DROP COLUMN IF EXISTS pulumi_custom_stack_name;

DROP TABLE IF EXISTS pulumi_backend_switch_requests;

ALTER TABLE stacks
    DROP COLUMN IF EXISTS pulumi_backend_mode,
    DROP COLUMN IF EXISTS pulumi_backend_fingerprint,
    DROP COLUMN IF EXISTS pulumi_backend_epoch,
    DROP COLUMN IF EXISTS pulumi_approved_mode,
    DROP COLUMN IF EXISTS pulumi_approved_fingerprint,
    DROP COLUMN IF EXISTS pulumi_approved_revision,
    DROP COLUMN IF EXISTS pulumi_approved_epoch,
    DROP COLUMN IF EXISTS pulumi_start_empty_request_id;
