// SPDX-License-Identifier: AGPL-3.0-or-later

// Package orgscope checks that an ID supplied by a caller names an object in
// the caller's organisation before it is stored as a link.
package orgscope

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Table is a table with id and org_id columns. It is never caller input.
type Table string

const (
	WorkerPools    Table = "worker_pools"
	Projects       Table = "projects"
	StackTemplates Table = "stack_templates"
	Integrations   Table = "org_integrations"
)

// ErrForeign means the ID names nothing in the organisation.
var ErrForeign = errors.New("not found in this org")

// Check verifies *id against the organisation. A nil or empty id links nothing
// and passes.
func Check(ctx context.Context, pool *pgxpool.Pool, table Table, orgID string, id *string) error {
	if id == nil || *id == "" {
		return nil
	}
	parsed, err := uuid.Parse(*id)
	if err != nil {
		return ErrForeign
	}
	var found bool
	err = pool.QueryRow(ctx,
		fmt.Sprintf(`SELECT TRUE FROM %s WHERE id = $1 AND org_id = $2`, table), parsed, orgID).Scan(&found)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrForeign
	}
	return err
}
