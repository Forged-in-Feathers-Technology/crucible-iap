// SPDX-License-Identifier: AGPL-3.0-or-later
package db

import (
	"context"
	"errors"
	"fmt"
	"net"

	"github.com/golang-migrate/migrate/v4"
	"github.com/golang-migrate/migrate/v4/database"
	migratepgx "github.com/golang-migrate/migrate/v4/database/pgx/v5"
	"github.com/golang-migrate/migrate/v4/source"
	"github.com/golang-migrate/migrate/v4/source/iofs"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/ponack/crucible-iap/migrations"
)

// connectionError retains the cause for errors.Is/As without exposing pgx's
// original DSN (ParseConfigError includes credentials) in process startup logs.
type connectionError struct {
	operation string
	reason    string
	cause     error
}

func (e *connectionError) Error() string { return e.operation + ": " + e.reason }
func (e *connectionError) Unwrap() error { return e.cause }

func safeConnectionError(operation string, err error) error {
	reason := "connection failed (check database configuration and availability)"
	var parseErr *pgconn.ParseConfigError
	var serverErr *pgconn.PgError
	var networkErr *net.OpError
	switch {
	case errors.As(err, &parseErr):
		reason = "invalid database connection configuration"
	case errors.Is(err, context.DeadlineExceeded):
		reason = "database connection deadline exceeded"
	case errors.Is(err, context.Canceled):
		reason = "database connection canceled"
	case errors.As(err, &serverErr):
		reason = "database rejected operation (SQLSTATE " + serverErr.Code + ")"
	case errors.As(err, &networkErr):
		reason = "database network connection failed"
	}
	return &connectionError{operation: operation, reason: reason, cause: err}
}

func Connect(ctx context.Context, dsn string) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, safeConnectionError("parse db config", err)
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, safeConnectionError("create pool", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, safeConnectionError("ping database", err)
	}
	return pool, nil
}

func Migrate(dsn string, down bool) error {
	src, err := iofs.New(migrations.FS, ".")
	if err != nil {
		return fmt.Errorf("load migrations: %w", err)
	}
	m, err := newMigrator(dsn, src)
	if err != nil {
		return err
	}
	defer m.Close()
	if down {
		return m.Steps(-1)
	}
	if err := m.Up(); err != nil && err != migrate.ErrNoChange {
		return err
	}
	return nil
}

// newMigrator takes ownership of src, including on initialization failure.
func newMigrator(dsn string, src source.Driver) (*migrate.Migrate, error) {
	driver, err := newMigrationDriver(dsn)
	if err != nil {
		_ = src.Close()
		return nil, err
	}
	m, err := migrate.NewWithInstance("iofs", src, "pgx5", driver)
	if err != nil {
		_ = driver.Close()
		_ = src.Close()
		return nil, fmt.Errorf("create migrator: %w", err)
	}
	return m, nil
}

func newMigrationDriver(dsn string) (database.Driver, error) {
	// Parse with pgxpool first, so pool_* options are consumed rather than sent
	// to Postgres. ConnConfig retains TLS, target_session_attrs and all fallbacks.
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, safeConnectionError("parse migration config", err)
	}
	sqlDB := stdlib.OpenDB(*cfg.ConnConfig)
	sqlDB.SetMaxOpenConns(1)
	// The driver reserves its own sql.Conn for both Lock and Unlock. It must
	// never borrow a pool connection and return it while holding a session lock.
	driver, err := migratepgx.WithInstance(sqlDB, &migratepgx.Config{})
	if err != nil {
		_ = sqlDB.Close()
		return nil, safeConnectionError("create migration driver", err)
	}
	return driver, nil
}
