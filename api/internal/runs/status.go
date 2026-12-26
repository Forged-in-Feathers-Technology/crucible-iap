// SPDX-License-Identifier: AGPL-3.0-or-later
package runs

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// CurrentStatus returns the status an executor must obey.
func CurrentStatus(ctx context.Context, pool *pgxpool.Pool, runID string) (string, error) {
	var status string
	err := pool.QueryRow(ctx, "SELECT status FROM runs WHERE id=$1", runID).Scan(&status)
	// Only terminal runs can be deleted. A missing row must never leave its
	// infrastructure work running after cancellation and deletion in the UI.
	if errors.Is(err, pgx.ErrNoRows) {
		return "canceled", nil
	}
	return status, err
}
