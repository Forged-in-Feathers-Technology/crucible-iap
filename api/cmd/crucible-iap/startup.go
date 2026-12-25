// SPDX-License-Identifier: AGPL-3.0-or-later
package main

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/ponack/crucible-iap/internal/db"
)

// bootDB holds the database steps of process start.
type bootDB struct {
	connect func(context.Context, string) (*pgxpool.Pool, error)
	migrate func(string, bool) error
}

func defaultBootDB() bootDB {
	return bootDB{connect: db.ConnectWithRetry, migrate: db.Migrate}
}

// api waits for Postgres before migrating, because the migrator itself does not
// retry. A failed migration is fatal and is not retried.
func (b bootDB) api(ctx context.Context, dsn string) (*pgxpool.Pool, error) {
	pool, err := b.connect(ctx, dsn)
	if err != nil {
		return nil, fmt.Errorf("connect to database: %w", err)
	}
	if err := b.migrate(dsn, false); err != nil {
		if pool != nil {
			pool.Close()
		}
		return nil, fmt.Errorf("migrate database: %w", err)
	}
	return pool, nil
}

func (b bootDB) worker(ctx context.Context, dsn string) (*pgxpool.Pool, error) {
	return b.connect(ctx, dsn)
}
