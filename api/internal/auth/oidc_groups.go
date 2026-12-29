// SPDX-License-Identifier: AGPL-3.0-or-later
package auth

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
)

// applyGroupMappings makes the user's SSO-managed memberships match the IdP
// groups claim: orgs with a matching map get the highest mapped role, and
// memberships previously granted this way that no longer match are removed.
// An empty or absent claim therefore removes all of them. Memberships added by
// invite or by an admin, and never matched by a mapping, are left alone.
func applyGroupMappings(ctx context.Context, pool *pgxpool.Pool, userID string, groups []string) error {
	if groups == nil {
		groups = []string{} // a NULL array would match nothing in NOT IN
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("sso group mapping: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	if _, err := tx.Exec(ctx, `
		DELETE FROM organization_members
		WHERE user_id = $1 AND sso_managed
		  AND org_id NOT IN (SELECT org_id FROM org_sso_group_maps WHERE group_claim = ANY($2))
	`, userID, groups); err != nil {
		return fmt.Errorf("sso group mapping: revoke: %w", err)
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO organization_members (org_id, user_id, role, sso_managed)
		SELECT DISTINCT ON (org_id) org_id, $1::uuid, role, true
		FROM org_sso_group_maps
		WHERE group_claim = ANY($2)
		ORDER BY org_id, CASE role WHEN 'admin' THEN 3 WHEN 'member' THEN 2 ELSE 1 END DESC
		ON CONFLICT (org_id, user_id) DO UPDATE SET role = EXCLUDED.role, sso_managed = true
	`, userID, groups); err != nil {
		return fmt.Errorf("sso group mapping: grant: %w", err)
	}
	return tx.Commit(ctx)
}
