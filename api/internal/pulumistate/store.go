// SPDX-License-Identifier: AGPL-3.0-or-later

package pulumistate

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const leaseDuration = 5 * time.Minute

var (
	ErrNotFound          = pgx.ErrNoRows
	ErrExists            = errors.New("stack already exists")
	ErrLeaseUnavailable  = errors.New("update lease is unavailable")
	ErrInvalidCheckpoint = errors.New("checkpoint is invalid; review the last usable checkpoint")
	ErrInvalidDeployment = errors.New("invalid deployment")
)

type Store struct {
	pool *pgxpool.Pool
}

type State struct {
	Project, Name             string
	Revision                  int64
	ResourceCount, PendingOps int
	InvalidCheckpointAt       *time.Time
}

type Update struct {
	ID, StackID, RunID, Kind string
	DryRun                   bool
}

func (s Store) orgForJob(ctx context.Context, job *jobIdentity) (string, error) {
	var orgID string
	err := s.pool.QueryRow(ctx, `
		SELECT s.org_id
		FROM runs r JOIN stacks s ON s.id = r.stack_id
		WHERE r.id = $1 AND s.id = $2 AND s.tool = 'pulumi'
	`, job.RunID, job.StackID).Scan(&orgID)
	return orgID, err
}

func (s Store) Get(ctx context.Context, stackID string) (State, error) {
	var v State
	err := s.pool.QueryRow(ctx, `
		SELECT project, name, revision, resource_count, pending_ops, invalid_checkpoint_at
		FROM pulumi_states WHERE stack_id = $1
	`, stackID).Scan(&v.Project, &v.Name, &v.Revision, &v.ResourceCount, &v.PendingOps, &v.InvalidCheckpointAt)
	return v, err
}

func (s Store) Create(ctx context.Context, stackID, orgID, project, name string, initial json.RawMessage) error {
	var compressed []byte
	if len(initial) > 0 {
		var err error
		compressed, err = compressDeployment(initial)
		if err != nil {
			return err
		}
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := lockStack(ctx, tx, stackID); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `
		INSERT INTO pulumi_states (stack_id, former_stack_id, org_id, project, name, deployment)
		VALUES ($1, $1, $2, $3, $4, $5) ON CONFLICT (stack_id) DO NOTHING
	`, stackID, orgID, project, name, compressed)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrExists
	}
	return tx.Commit(ctx)
}

func (s Store) Export(ctx context.Context, stackID string) (json.RawMessage, error) {
	var compressed []byte
	if err := s.pool.QueryRow(ctx, `SELECT deployment FROM pulumi_states WHERE stack_id = $1`, stackID).Scan(&compressed); err != nil {
		return nil, err
	}
	if len(compressed) == 0 {
		return json.RawMessage("{}"), nil
	}
	r, err := gzip.NewReader(bytes.NewReader(compressed))
	if err != nil {
		return nil, err
	}
	defer r.Close()
	return io.ReadAll(r)
}

func compressDeployment(raw []byte) ([]byte, error) {
	var buf bytes.Buffer
	w := gzip.NewWriter(&buf)
	if _, err := w.Write(raw); err != nil {
		return nil, err
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func (s Store) CreateUpdate(ctx context.Context, stackID, runID, kind string, dryRun bool, tokenExp time.Time) (string, error) {
	var id string
	err := s.pool.QueryRow(ctx, `
		INSERT INTO pulumi_updates (stack_id, run_id, kind, dry_run, token_expires_at)
		VALUES ($1, $2, $3, $4, $5) RETURNING id
	`, stackID, runID, kind, dryRun, tokenExp).Scan(&id)
	return id, err
}

func (s Store) GetUpdate(ctx context.Context, stackID, updateID string) (Update, error) {
	var u Update
	err := s.pool.QueryRow(ctx, `
		SELECT id, stack_id, run_id, kind, dry_run
		FROM pulumi_updates WHERE stack_id = $1 AND id = $2
	`, stackID, updateID).Scan(&u.ID, &u.StackID, &u.RunID, &u.Kind, &u.DryRun)
	return u, err
}

func lockStack(ctx context.Context, tx pgx.Tx, stackID string) error {
	var id string
	return tx.QueryRow(ctx, `SELECT id FROM stacks WHERE id = $1 FOR UPDATE`, stackID).Scan(&id)
}

func (s Store) StartUpdate(ctx context.Context, stackID, updateID string) (int64, string, time.Time, error) {
	var expiry time.Time
	var random [32]byte
	if _, err := rand.Read(random[:]); err != nil {
		return 0, "", expiry, err
	}
	token := hex.EncodeToString(random[:])
	hash := sha256.Sum256([]byte(token))
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, "", expiry, err
	}
	defer tx.Rollback(ctx)
	if err := lockStack(ctx, tx, stackID); err != nil {
		return 0, "", expiry, err
	}
	var rev int64
	var invalid bool
	if err := tx.QueryRow(ctx, `
		SELECT revision, invalid_checkpoint_at IS NOT NULL FROM pulumi_states WHERE stack_id = $1
	`, stackID).Scan(&rev, &invalid); err != nil {
		return 0, "", expiry, err
	}
	err = tx.QueryRow(ctx, `
		UPDATE pulumi_updates
		SET lease_hash = $3, started_at = now(), lease_expires_at = LEAST(clock_timestamp() + interval '5 minutes', token_expires_at)
		WHERE stack_id = $1 AND id = $2 AND started_at IS NULL AND completed_at IS NULL
		  AND token_expires_at > clock_timestamp() AND (dry_run OR NOT $4)
		RETURNING lease_expires_at
	`, stackID, updateID, hash[:], invalid).Scan(&expiry)
	if errors.Is(err, ErrNotFound) {
		if invalid {
			return 0, "", expiry, ErrInvalidCheckpoint
		}
		return 0, "", expiry, ErrLeaseUnavailable
	}
	if err != nil {
		return 0, "", expiry, err
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, "", expiry, err
	}
	return rev + 1, token, expiry, nil
}

func (s Store) UpdateByToken(ctx context.Context, token string) (Update, error) {
	var u Update
	hash := sha256.Sum256([]byte(token))
	err := s.pool.QueryRow(ctx, `
		SELECT id, stack_id, run_id, kind, dry_run
		FROM pulumi_updates
		WHERE lease_hash = $1 AND completed_at IS NULL AND lease_expires_at > clock_timestamp()
	`, hash[:]).Scan(&u.ID, &u.StackID, &u.RunID, &u.Kind, &u.DryRun)
	return u, err
}

func deploymentCounts(raw json.RawMessage) (int, int, error) {
	var deployment struct {
		Resources []json.RawMessage `json:"resources"`
		Pending   []json.RawMessage `json:"pending_operations"`
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' || json.Unmarshal(raw, &deployment) != nil {
		return 0, 0, ErrInvalidDeployment
	}
	return len(deployment.Resources), len(deployment.Pending), nil
}

func (s Store) WriteCheckpoint(ctx context.Context, u Update, raw json.RawMessage) error {
	resources, pending, err := deploymentCounts(raw)
	if err != nil {
		return err
	}
	compressed, err := compressDeployment(raw)
	if err != nil {
		return err
	}
	return s.updateCheckpoint(ctx, u, compressed, resources, pending, false)
}

func (s Store) updateCheckpoint(ctx context.Context, u Update, compressed []byte, resources, pending int, invalid bool) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	if err := lockStack(ctx, tx, u.StackID); err != nil {
		return err
	}
	var active string
	err = tx.QueryRow(ctx, `
		SELECT id FROM pulumi_updates WHERE id = $1 AND stack_id = $2
		  AND NOT dry_run AND completed_at IS NULL AND lease_expires_at > clock_timestamp()
		FOR UPDATE
	`, u.ID, u.StackID).Scan(&active)
	if errors.Is(err, ErrNotFound) {
		return ErrLeaseUnavailable
	}
	if err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `
		UPDATE pulumi_states SET revision = revision + 1, updated_at = now(),
		  deployment = CASE WHEN $5 THEN deployment ELSE $2 END,
		  resource_count = CASE WHEN $5 THEN resource_count ELSE $3 END,
		  pending_ops = CASE WHEN $5 THEN pending_ops ELSE $4 END,
		  invalid_checkpoint_at = CASE WHEN $5 THEN now() ELSE NULL END
		WHERE stack_id = $1 AND invalid_checkpoint_at IS NULL
	`, u.StackID, compressed, resources, pending, invalid)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return ErrInvalidCheckpoint
	}
	return tx.Commit(ctx)
}

func (s Store) Complete(ctx context.Context, u Update, status string) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE pulumi_updates SET status = $3, completed_at = now()
		WHERE id = $1 AND stack_id = $2 AND completed_at IS NULL AND lease_expires_at > clock_timestamp()
	`, u.ID, u.StackID, status)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrLeaseUnavailable
	}
	return err
}

func (s Store) Renew(ctx context.Context, u Update, duration time.Duration) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE pulumi_updates SET lease_expires_at = LEAST(clock_timestamp() + $3::bigint * interval '1 second', token_expires_at)
		WHERE id = $1 AND stack_id = $2 AND completed_at IS NULL AND lease_expires_at > clock_timestamp()
	`, u.ID, u.StackID, min(int64(duration/time.Second), int64(leaseDuration/time.Second)))
	if err == nil && tag.RowsAffected() == 0 {
		return ErrLeaseUnavailable
	}
	return err
}
