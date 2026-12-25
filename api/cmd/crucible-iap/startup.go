// SPDX-License-Identifier: AGPL-3.0-or-later
package main

import (
	"context"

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

func (b bootDB) api(ctx context.Context, dsn string) (*pgxpool.Pool, error) {
	if err := b.migrate(dsn, false); err != nil {
		return nil, err
	}
	return b.connect(ctx, dsn)
}

func (b bootDB) worker(ctx context.Context, dsn string) (*pgxpool.Pool, error) {
	return b.connect(ctx, dsn)
}
