-- Default runner image moves to the org path (ART-01, D-18).
--
-- Images are published under ghcr.io/forged-in-feathers-technology. Only the
-- exact old default moves: a custom image or a pinned tag is the operator's
-- choice and stays as it was set. The column default follows, so a database
-- created from here on starts on the org path. Stack, blueprint and template
-- runner_image values are not touched.
UPDATE system_settings
SET    runner_default_image = 'ghcr.io/forged-in-feathers-technology/crucible-iap-runner:latest'
WHERE  runner_default_image = 'ghcr.io/ponack/crucible-iap-runner:latest';

ALTER TABLE system_settings
    ALTER COLUMN runner_default_image SET DEFAULT 'ghcr.io/forged-in-feathers-technology/crucible-iap-runner:latest';
