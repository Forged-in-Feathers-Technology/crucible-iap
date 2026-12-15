-- Exact-match reverse of 085: only a value equal to the org-path default goes
-- back to the old one. Custom images and pinned tags are not touched.
UPDATE system_settings
SET    runner_default_image = 'ghcr.io/ponack/crucible-iap-runner:latest'
WHERE  runner_default_image = 'ghcr.io/forged-in-feathers-technology/crucible-iap-runner:latest';

ALTER TABLE system_settings
    ALTER COLUMN runner_default_image SET DEFAULT 'ghcr.io/ponack/crucible-iap-runner:latest';
