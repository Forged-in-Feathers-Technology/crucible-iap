// SPDX-License-Identifier: AGPL-3.0-or-later
package db

import (
	"context"
	"net"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/golang-migrate/migrate/v4/database"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func isolatedDatabase(t *testing.T) (string, string) {
	t.Helper()
	raw := os.Getenv("TEST_DATABASE_URL")
	if raw == "" {
		t.Fatal("TEST_DATABASE_URL required; role must be allowed CREATE DATABASE")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	adminCfg, err := pgxpool.ParseConfig(raw)
	if err != nil {
		t.Fatal("TEST_DATABASE_URL did not parse")
	}
	admin, err := pgx.ConnectConfig(ctx, adminCfg.ConnConfig)
	if err != nil {
		t.Fatal(err)
	}
	name := "p07_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()); err != nil {
		_ = admin.Close(ctx)
		t.Fatalf("test role needs CREATE DATABASE: %v", err)
	}
	t.Cleanup(func() {
		cleanupCtx, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		_, err := admin.Exec(cleanupCtx, "DROP DATABASE "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)")
		if err != nil {
			t.Errorf("drop isolated database: %v", err)
		}
		_ = admin.Close(cleanupCtx)
	})
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" {
		t.Fatal("TEST_DATABASE_URL must be a postgres URL")
	}
	u.Path = "/" + name
	return u.String(), name
}

func fallbackDSN(t *testing.T, raw string) string {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal(err)
	}
	// Reserve then close an ephemeral port: no server exists at the first endpoint.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dead := l.Addr().String()
	_ = l.Close()
	u.Host = dead + "," + u.Host
	q := u.Query()
	q.Set("target_session_attrs", "read-write")
	q.Set("connect_timeout", "2")
	q.Set("pool_max_conns", "3")
	u.RawQuery = q.Encode()
	return u.String()
}

func TestMigrate_MultiHostDSN(t *testing.T) {
	raw, _ := isolatedDatabase(t)
	dsn := fallbackDSN(t, raw)
	if err := Migrate(dsn, false); err != nil {
		t.Fatalf("multi-host migration: %v", err)
	}
	pool, err := Connect(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	var dirty bool
	if err := pool.QueryRow(context.Background(), "SELECT dirty FROM schema_migrations").Scan(&dirty); err != nil || dirty {
		t.Fatalf("migration version: dirty=%v err=%v", dirty, err)
	}
	if pool.Config().MaxConns != 3 {
		t.Fatal("pool setting lost")
	}
	if err := Migrate(dsn, false); err != nil {
		t.Fatalf("no-change migration: %v", err)
	}
	if err := Migrate(dsn, true); err != nil {
		t.Fatalf("down-one migration: %v", err)
	}
	if err := Migrate(dsn, false); err != nil {
		t.Fatalf("reapply: %v", err)
	}
}

func TestMigrate_AdvisoryLock(t *testing.T) {
	raw, name := isolatedDatabase(t)
	if err := Migrate(raw, false); err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.New(context.Background(), raw)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	conn, err := pool.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	lockID, err := database.GenerateAdvisoryLockId(name, "public", "schema_migrations")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(context.Background(), "SELECT pg_advisory_lock($1)", lockID); err != nil {
		t.Fatal(err)
	}
	defer conn.Exec(context.Background(), "SELECT pg_advisory_unlock($1)", lockID)
	done := make(chan error, 1)
	go func() { done <- Migrate(fallbackDSN(t, raw), false) }()
	waitForAdvisoryWaiter(t, pool, done)
	if _, err := conn.Exec(context.Background(), "SELECT pg_advisory_unlock($1)", lockID); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("migrator did not finish after lock release")
	}
	var remaining int
	if err := pool.QueryRow(context.Background(), "SELECT count(*) FROM pg_locks WHERE locktype='advisory' AND database=(SELECT oid FROM pg_database WHERE datname=current_database())").Scan(&remaining); err != nil || remaining != 0 {
		t.Fatalf("migration leaked session lock: count=%d err=%v", remaining, err)
	}
}

func waitForAdvisoryWaiter(t *testing.T, pool *pgxpool.Pool, done <-chan error) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case err := <-done:
			t.Fatalf("migration bypassed session lock: %v", err)
		case <-deadline:
			t.Fatal("no waiting migration advisory lock observed")
		case <-ticker.C:
			var waiting bool
			err := pool.QueryRow(context.Background(), "SELECT EXISTS(SELECT 1 FROM pg_locks WHERE locktype='advisory' AND NOT granted AND database=(SELECT oid FROM pg_database WHERE datname=current_database()))").Scan(&waiting)
			if err != nil {
				t.Fatal(err)
			}
			if waiting {
				return
			}
		}
	}
}

func TestMigrate_CredentialsAreNotInErrors(t *testing.T) {
	secret := "synthetic-password-never-log"
	for _, raw := range []string{"postgres://user:" + secret + "@localhost/db?sslmode=invalid", "host=localhost password=" + secret + " sslmode=invalid"} {
		for _, operation := range []func(string) error{
			func(dsn string) error { return Migrate(dsn, false) },
			func(dsn string) error {
				p, err := Connect(context.Background(), dsn)
				if p != nil {
					p.Close()
				}
				return err
			},
		} {
			err := operation(raw)
			if err == nil {
				t.Fatal("invalid configuration unexpectedly accepted")
			}
			if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), raw) {
				t.Fatal("database error leaked credentials")
			}
		}
	}
}
