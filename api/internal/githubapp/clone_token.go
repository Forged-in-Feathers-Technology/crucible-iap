// SPDX-License-Identifier: AGPL-3.0-or-later
package githubapp

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/ponack/crucible-iap/internal/vault"
)

// CloneToken returns a short-lived installation token for cloning a stack's
// repository when the stack is bound to a GitHub App installation. It returns
// ("", nil) when the stack has no installation, so the caller keeps whatever
// credential it already has (for example the stack's PAT integration).
func CloneToken(ctx context.Context, pool *pgxpool.Pool, v *vault.Vault, stackID string) (string, error) {
	var installationID *int64
	err := pool.QueryRow(ctx, `
		SELECT gi.installation_id
		FROM stacks s
		LEFT JOIN github_app_installations gi ON gi.id = s.github_installation_uuid
		WHERE s.id = $1
	`, stackID).Scan(&installationID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if installationID == nil {
		return "", nil
	}
	return NewService(pool, v).InstallationToken(ctx, *installationID)
}
