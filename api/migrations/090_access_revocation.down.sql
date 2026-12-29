DROP INDEX IF EXISTS users_oidc_identity;
ALTER TABLE users DROP COLUMN IF EXISTS oidc_issuer, DROP COLUMN IF EXISTS oidc_subject;
ALTER TABLE organization_members DROP COLUMN IF EXISTS sso_managed;
