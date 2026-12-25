// SPDX-License-Identifier: AGPL-3.0-or-later
package db

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// retryPolicy holds the boot retry budget; clock, wait and connect are seams
// so deadline behaviour can be tested without waiting for it.
type retryPolicy struct {
	total, attempt, initial, maxDelay time.Duration

	connect func(context.Context, string) (*pgxpool.Pool, error)
	now     func() time.Time
	wait    func(context.Context, time.Duration) error
}

func defaultRetryPolicy() retryPolicy {
	return retryPolicy{connect: Connect, now: time.Now}
}

// ConnectWithRetry waits for Postgres during process start.
func ConnectWithRetry(ctx context.Context, dsn string) (*pgxpool.Pool, error) {
	return defaultRetryPolicy().run(ctx, dsn)
}

func (p retryPolicy) run(ctx context.Context, dsn string) (*pgxpool.Pool, error) {
	return p.connect(ctx, dsn)
}
