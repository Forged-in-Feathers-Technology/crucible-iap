// SPDX-License-Identifier: AGPL-3.0-or-later
package db

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

var errUnavailable = errors.New("unavailable")

// fakeRetry returns a policy with the production budget and a clock that only
// advances when the policy waits or an attempt "takes" attemptCost.
func fakeRetry(attemptCost time.Duration, delays *[]time.Duration, attempts *int) retryPolicy {
	clock := time.Unix(0, 0)
	p := defaultRetryPolicy()
	p.now = func() time.Time { return clock }
	p.wait = func(ctx context.Context, d time.Duration) error {
		*delays = append(*delays, d)
		clock = clock.Add(d)
		return ctx.Err()
	}
	p.connect = func(context.Context, string) (*pgxpool.Pool, error) {
		*attempts++
		clock = clock.Add(attemptCost)
		return nil, errUnavailable
	}
	return p
}

const retryDSN = "postgres://user:pw@127.0.0.1:1/db?sslmode=disable"

func TestConnectWithRetry_Recovers(t *testing.T) {
	raw := os.Getenv("TEST_DATABASE_URL")
	if raw == "" {
		t.Fatal("TEST_DATABASE_URL required")
	}
	var delays []time.Duration
	var attempts int
	p := fakeRetry(0, &delays, &attempts)
	p.connect = func(ctx context.Context, dsn string) (*pgxpool.Pool, error) {
		if attempts++; attempts < 3 {
			return nil, errUnavailable
		}
		return Connect(ctx, dsn)
	}
	pool, err := p.run(context.Background(), raw)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if attempts != 3 || len(delays) != 2 {
		t.Fatalf("attempts=%d delays=%v", attempts, delays)
	}
	if err := pool.Ping(context.Background()); err != nil {
		t.Fatalf("returned pool unusable: %v", err)
	}
}

func TestConnectWithRetry_Backoff(t *testing.T) {
	var delays []time.Duration
	var attempts int
	_, err := fakeRetry(0, &delays, &attempts).run(context.Background(), retryDSN)
	if !errors.Is(err, errUnavailable) {
		t.Fatalf("err=%v", err)
	}
	var total time.Duration
	for i, d := range delays {
		total += d
		want := min(time.Second<<min(i, 6), 60*time.Second)
		if i < len(delays)-1 && d != want {
			t.Fatalf("delay %d = %v, want %v", i, d, want)
		}
		if d > 60*time.Second {
			t.Fatalf("delay %v exceeds cap", d)
		}
	}
	if total != 5*time.Minute {
		t.Fatalf("waited %v, want the five-minute budget", total)
	}
}

func TestConnectWithRetry_Deadline(t *testing.T) {
	var delays []time.Duration
	var attempts int
	p := fakeRetry(50*time.Second, &delays, &attempts)
	var clockUsed time.Duration
	start := p.now()
	if _, err := p.run(context.Background(), retryDSN); err == nil {
		t.Fatal("expected failure")
	}
	clockUsed = p.now().Sub(start)
	// The last attempt may start just inside the budget.
	if clockUsed > 5*time.Minute+50*time.Second || attempts < 2 {
		t.Fatalf("used %v over %d attempts", clockUsed, attempts)
	}
}

func TestConnectWithRetry_AttemptDeadline(t *testing.T) {
	p := defaultRetryPolicy()
	p.total, p.attempt, p.initial = 200*time.Millisecond, 30*time.Millisecond, time.Millisecond
	var attempts int
	p.connect = func(ctx context.Context, _ string) (*pgxpool.Pool, error) {
		attempts++
		<-ctx.Done()
		return nil, ctx.Err()
	}
	began := time.Now()
	_, err := p.run(context.Background(), retryDSN)
	if err == nil || attempts < 2 || time.Since(began) > 2*time.Second {
		t.Fatalf("attempts=%d elapsed=%v err=%v", attempts, time.Since(began), err)
	}
}

func TestConnectWithRetry_ParentCanceled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	p := defaultRetryPolicy()
	p.connect = func(context.Context, string) (*pgxpool.Pool, error) {
		cancel()
		return nil, errUnavailable
	}
	began := time.Now()
	_, err := p.run(ctx, retryDSN)
	if !errors.Is(err, context.Canceled) || time.Since(began) > time.Second {
		t.Fatalf("elapsed=%v err=%v", time.Since(began), err)
	}
}

func TestConnectWithRetry_BadConfigFailsAtOnce(t *testing.T) {
	var delays []time.Duration
	var attempts int
	p := fakeRetry(0, &delays, &attempts)
	_, err := p.run(context.Background(), "postgres://user:synthetic-secret@localhost/db?sslmode=invalid")
	if err == nil || len(delays) != 0 || attempts != 0 {
		t.Fatalf("attempts=%d delays=%v err=%v", attempts, delays, err)
	}
	if strings.Contains(err.Error(), "synthetic-secret") {
		t.Fatal("error leaked credentials")
	}
}
