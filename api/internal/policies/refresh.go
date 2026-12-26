// SPDX-License-Identifier: AGPL-3.0-or-later
package policies

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/ponack/crucible-iap/internal/policy"
)

// Queryer is the database read boundary for attached policy snapshots.
type Queryer interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}

// LoadError identifies the requested policy set without storing policy source.
type LoadError struct {
	IDs   []string
	Cause error
}

func (e *LoadError) Error() string { return e.Cause.Error() }
func (e *LoadError) Unwrap() error { return e.Cause }

// EvaluateCurrentByIDs loads every requested policy before consulting compilation
// caches. A cached allow can never hide a missing or unreadable row. A policy
// that has been deactivated is switched off: it is left out and yields no record.
func EvaluateCurrentByIDs(ctx context.Context, db Queryer, engine *policy.Engine, ids []string, input map[string]any) (result policy.Result, records []policy.EvalRecord, err error) {
	defer func() {
		if err != nil {
			err = &LoadError{IDs: append([]string(nil), ids...), Cause: err}
		}
	}()
	if len(ids) == 0 {
		return policy.Result{Allow: true}, nil, nil
	}
	rows, err := db.Query(ctx, `SELECT id, name, type, body, updated_at, is_active FROM policies WHERE id = ANY($1)`, ids)
	if err != nil {
		return policy.Result{}, nil, fmt.Errorf("load policies %v: %w", ids, err)
	}
	defer rows.Close()
	sources := make(map[string]policy.VersionedPolicy, len(ids))
	inactive := make(map[string]bool, len(ids))
	for rows.Next() {
		var p policy.VersionedPolicy
		var active bool
		if err := rows.Scan(&p.ID, &p.Name, &p.Type, &p.Source, &p.UpdatedAt, &active); err != nil {
			return policy.Result{}, nil, fmt.Errorf("scan policies %v: %w", ids, err)
		}
		sources[p.ID] = p
		inactive[p.ID] = !active
	}
	if err := rows.Err(); err != nil {
		return policy.Result{}, nil, fmt.Errorf("read policies %v: %w", ids, err)
	}
	rows.Close()
	snapshot := make([]policy.VersionedPolicy, 0, len(sources))
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		p, ok := sources[id]
		if !ok {
			return policy.Result{}, nil, fmt.Errorf("policy %s not found", id)
		}
		if !inactive[id] {
			snapshot = append(snapshot, p)
		}
		delete(sources, id)
	}
	return engine.EvaluateSnapshot(ctx, snapshot, input)
}

// CollectIDs never returns a partial attachment list after a database error.
func CollectIDs(rows pgx.Rows) ([]string, error) {
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan policy ids: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read policy ids: %w", err)
	}
	return ids, nil
}
