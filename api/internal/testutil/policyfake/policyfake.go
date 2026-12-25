// SPDX-License-Identifier: AGPL-3.0-or-later
// Package policyfake injects failures at policy database read boundaries.
package policyfake

import (
	"context"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5"
)

// Queryer wraps real database rows so integration tests can fail scanning or a
// late iteration without modifying shared database schemas or global hooks.
type Queryer struct {
	DB interface {
		Query(context.Context, string, ...any) (pgx.Rows, error)
	}
	Match        string
	ScanFailure  bool
	RowsFailure  bool
	QueryFailure bool
}

func (q Queryer) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if !strings.Contains(sql, q.Match) {
		return q.DB.Query(ctx, sql, args...)
	}
	if q.QueryFailure {
		return nil, errors.New("injected policy database failure")
	}
	rows, err := q.DB.Query(ctx, sql, args...)
	if err != nil {
		return nil, err
	}
	return faultyRows{Rows: rows, scan: q.ScanFailure, late: q.RowsFailure}, nil
}

type faultyRows struct {
	pgx.Rows
	scan, late bool
}

func (r faultyRows) Scan(dest ...any) error {
	if r.scan {
		return errors.New("injected policy scan failure")
	}
	return r.Rows.Scan(dest...)
}
func (r faultyRows) Err() error {
	if r.late {
		return errors.New("injected late policy rows failure")
	}
	return r.Rows.Err()
}
