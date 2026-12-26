// SPDX-License-Identifier: AGPL-3.0-or-later
package db

import (
	"context"
	"fmt"
	"log/slog"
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
	return retryPolicy{
		total:    5 * time.Minute,
		attempt:  time.Minute,
		initial:  time.Second,
		maxDelay: time.Minute,
		connect:  Connect,
		now:      time.Now,
		wait:     sleepContext,
	}
}

func sleepContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// ConnectWithRetry waits for Postgres during process start. It gives up after
// five minutes so a wrong configuration still ends in a non-zero exit.
func ConnectWithRetry(ctx context.Context, dsn string) (*pgxpool.Pool, error) {
	return defaultRetryPolicy().run(ctx, dsn)
}

func (p retryPolicy) run(ctx context.Context, dsn string) (*pgxpool.Pool, error) {
	// A DSN that does not parse cannot start working by waiting.
	if _, err := pgxpool.ParseConfig(dsn); err != nil {
		return nil, safeConnectionError("parse db config", err)
	}
	deadline := p.now().Add(p.total)
	delay := p.initial
	for attempt := 1; ; attempt++ {
		pool, err := p.try(ctx, dsn, deadline.Sub(p.now()))
		if err == nil {
			return pool, nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, fmt.Errorf("connect to database: %w", ctxErr)
		}
		remaining := deadline.Sub(p.now())
		if remaining <= 0 {
			return nil, fmt.Errorf("database unavailable after %d attempts: %w", attempt, err)
		}
		pause := min(delay, remaining)
		slog.Warn("database: connection attempt failed", "attempt", attempt, "retry_in", pause, "err", err)
		if err := p.wait(ctx, pause); err != nil {
			return nil, fmt.Errorf("connect to database: %w", err)
		}
		// The final pause can use up the budget; do not start a dead attempt.
		if !p.now().Before(deadline) {
			return nil, fmt.Errorf("database unavailable after %d attempts: %w", attempt, err)
		}
		delay = min(delay*2, p.maxDelay)
	}
}

func (p retryPolicy) try(ctx context.Context, dsn string, remaining time.Duration) (*pgxpool.Pool, error) {
	attemptCtx, cancel := context.WithTimeout(ctx, min(p.attempt, remaining))
	defer cancel()
	return p.connect(attemptCtx, dsn)
}
