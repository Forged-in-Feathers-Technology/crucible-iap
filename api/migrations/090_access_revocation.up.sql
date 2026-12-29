-- sso_managed marks memberships granted by an SSO group mapping, so they can be
-- removed when the group goes away. Existing rows are marked at the member's next
-- sign-in if a mapping still matches.
ALTER TABLE organization_members ADD COLUMN sso_managed BOOLEAN NOT NULL DEFAULT false;

-- The identity-provider account a user is bound to.
ALTER TABLE users ADD COLUMN oidc_issuer TEXT, ADD COLUMN oidc_subject TEXT;
CREATE UNIQUE INDEX users_oidc_identity ON users (oidc_issuer, oidc_subject) WHERE oidc_subject IS NOT NULL;
