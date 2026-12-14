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
	"github.com/jackc/pgx/v5/pgconn"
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
	Epoch                    *int64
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
	return decompressDeployment(compressed)
}

// readPreview exports the exact checkpoint used to establish the immutable
// preview binding. The same lock serializes checkpoint writes and export.
func (s Store) readPreview(ctx context.Context, job *jobIdentity, project, name string) (json.RawMessage, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	gate, err := lockUpdateGate(ctx, tx, job, project, name, true)
	if err != nil {
		return nil, err
	}
	if err := bindPreview(ctx, tx, job, gate); err != nil {
		return nil, err
	}
	var compressed []byte
	if err := tx.QueryRow(ctx, `SELECT deployment FROM pulumi_states WHERE stack_id = $1`, job.StackID).Scan(&compressed); err != nil {
		return nil, err
	}
	raw, err := decompressDeployment(compressed)
	if err != nil {
		return nil, err
	}
	return raw, tx.Commit(ctx)
}

func decompressDeployment(compressed []byte) (json.RawMessage, error) {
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

type updateGate struct {
	input   mutationInput
	invalid bool
}

func lockUpdateGate(ctx context.Context, tx pgx.Tx, job *jobIdentity, project, name string, dryRun bool) (updateGate, error) {
	gate := updateGate{input: mutationInput{phase: job.Phase, dryRun: dryRun}}
	if err := lockStack(ctx, tx, job.StackID); err != nil {
		return gate, err
	}
	var status string
	var previewEnded bool
	err := tx.QueryRow(ctx, `
		SELECT status, pulumi_preview_revision, (finished_at IS NOT NULL OR approved_at IS NOT NULL)
		FROM runs WHERE id = $1 AND stack_id = $2 FOR UPDATE
	`, job.RunID, job.StackID).Scan(&status, &gate.input.previewRevision, &previewEnded)
	if err != nil {
		return gate, err
	}
	if !activePhase(job.Phase, status) || (job.Phase != "apply" && previewEnded) {
		return gate, errInactiveRun
	}
	err = tx.QueryRow(ctx, `
		SELECT revision, pending_ops, invalid_checkpoint_at IS NOT NULL
		FROM pulumi_states WHERE stack_id = $1 AND project = $2 AND name = $3 FOR UPDATE
	`, job.StackID, project, name).Scan(&gate.input.revision, &gate.input.pendingOps, &gate.invalid)
	if err != nil || dryRun {
		return gate, err
	}
	err = tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM pulumi_updates WHERE stack_id = $1 AND NOT dry_run
		  AND completed_at IS NULL AND lease_expires_at > clock_timestamp()
		  AND epoch = (SELECT lease_epoch FROM pulumi_states WHERE stack_id = $1))
	`, job.StackID).Scan(&gate.input.liveLease)
	return gate, err
}

func bindPreview(ctx context.Context, tx pgx.Tx, job *jobIdentity, gate updateGate) error {
	if job.Phase == "apply" {
		return nil
	}
	if bound := gate.input.previewRevision; bound != nil {
		if *bound != gate.input.revision {
			return errStalePreview
		}
		return nil
	}
	_, err := tx.Exec(ctx, `UPDATE runs SET pulumi_preview_revision = $1 WHERE id = $2 AND stack_id = $3`,
		gate.input.revision, job.RunID, job.StackID)
	return err
}

func (g updateGate) check() error {
	if !g.input.dryRun && g.input.phase == "apply" && g.input.pendingOps == 0 && g.invalid {
		return ErrInvalidCheckpoint
	}
	if err := checkMutation(g.input); err != nil {
		return err
	}
	return nil
}

func (s Store) CreateUpdate(ctx context.Context, job *jobIdentity, project, name, kind string, dryRun bool) (string, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return "", err
	}
	defer tx.Rollback(ctx)
	gate, err := lockUpdateGate(ctx, tx, job, project, name, dryRun)
	if err != nil {
		return "", err
	}
	if err := gate.check(); err != nil {
		return "", err
	}
	if dryRun {
		if err := bindPreview(ctx, tx, job, gate); err != nil {
			return "", err
		}
	}
	var id string
	err = tx.QueryRow(ctx, `
		INSERT INTO pulumi_updates (stack_id, run_id, kind, dry_run, token_expires_at)
		VALUES ($1, $2, $3, $4, $5) RETURNING id
	`, job.StackID, job.RunID, kind, dryRun, job.ExpiresAt.Time).Scan(&id)
	if err != nil {
		return "", err
	}
	return id, tx.Commit(ctx)
}

func (s Store) GetUpdate(ctx context.Context, stackID, updateID string) (Update, error) {
	var u Update
	err := s.pool.QueryRow(ctx, `
		SELECT id, stack_id, run_id, kind, dry_run, epoch
		FROM pulumi_updates WHERE stack_id = $1 AND id = $2
	`, stackID, updateID).Scan(&u.ID, &u.StackID, &u.RunID, &u.Kind, &u.DryRun, &u.Epoch)
	return u, err
}

func lockStack(ctx context.Context, tx pgx.Tx, stackID string) error {
	var id string
	return tx.QueryRow(ctx, `SELECT id FROM stacks WHERE id = $1 FOR UPDATE`, stackID).Scan(&id)
}

func (s Store) StartUpdate(ctx context.Context, job *jobIdentity, project, name string, u Update) (int64, string, error) {
	var random [32]byte
	if _, err := rand.Read(random[:]); err != nil {
		return 0, "", err
	}
	token := hex.EncodeToString(random[:])
	hash := sha256.Sum256([]byte(token))
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, "", err
	}
	defer tx.Rollback(ctx)
	gate, err := lockUpdateGate(ctx, tx, job, project, name, u.DryRun)
	if err != nil {
		return 0, "", err
	}
	if err := gate.check(); err != nil {
		return 0, "", err
	}
	var epoch *int64
	if u.DryRun {
		if err := bindPreview(ctx, tx, job, gate); err != nil {
			return 0, "", err
		}
	} else {
		var n int64
		if err := tx.QueryRow(ctx, `
			UPDATE pulumi_states SET lease_epoch = lease_epoch + 1 WHERE stack_id = $1 RETURNING lease_epoch
		`, job.StackID).Scan(&n); err != nil {
			return 0, "", err
		}
		epoch = &n
	}
	tag, err := tx.Exec(ctx, `
		UPDATE pulumi_updates SET lease_hash = $4, started_at = now(), epoch = $5,
			token_expires_at = LEAST(token_expires_at, $6),
			lease_expires_at = LEAST(clock_timestamp() + interval '5 minutes', token_expires_at, $6)
		WHERE stack_id = $1 AND id = $2 AND run_id = $3 AND started_at IS NULL AND completed_at IS NULL
		  AND token_expires_at > clock_timestamp() AND $6 > clock_timestamp()
	`, job.StackID, u.ID, job.RunID, hash[:], epoch, job.ExpiresAt.Time)
	if err != nil {
		return 0, "", err
	}
	if tag.RowsAffected() != 1 {
		return 0, "", ErrLeaseUnavailable
	}
	return gate.input.revision + 1, token, tx.Commit(ctx)
}

func (s Store) UpdateByToken(ctx context.Context, token string) (Update, error) {
	var u Update
	var active bool
	hash := sha256.Sum256([]byte(token))
	err := s.pool.QueryRow(ctx, `
		SELECT u.id, u.stack_id, u.run_id, u.kind, u.dry_run, u.epoch,
		       (u.completed_at IS NULL AND u.lease_expires_at > clock_timestamp()
		        AND (u.dry_run OR u.epoch = s.lease_epoch)) IS TRUE
		FROM pulumi_updates u JOIN pulumi_states s ON s.stack_id = u.stack_id WHERE u.lease_hash = $1
	`, hash[:]).Scan(&u.ID, &u.StackID, &u.RunID, &u.Kind, &u.DryRun, &u.Epoch, &active)
	if err == nil && !active {
		return u, errStaleLease
	}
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
	if u.DryRun {
		return errPreviewWrite
	}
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
		  AND NOT dry_run AND epoch = $3 AND completed_at IS NULL AND lease_expires_at > clock_timestamp()
		FOR UPDATE
	`, u.ID, u.StackID, u.Epoch).Scan(&active)
	if errors.Is(err, ErrNotFound) {
		return errStaleLease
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
		WHERE stack_id = $1 AND lease_epoch = $6 AND invalid_checkpoint_at IS NULL
	`, u.StackID, compressed, resources, pending, invalid, u.Epoch)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		var epoch int64
		if err := tx.QueryRow(ctx, `SELECT lease_epoch FROM pulumi_states WHERE stack_id = $1`, u.StackID).Scan(&epoch); err != nil {
			return err
		}
		if u.Epoch == nil || epoch != *u.Epoch {
			return errStaleLease
		}
		return ErrInvalidCheckpoint
	}
	return tx.Commit(ctx)
}

func (s Store) Complete(ctx context.Context, u Update, status string) error {
	tag, err := s.pool.Exec(ctx, `
		UPDATE pulumi_updates SET status = $3, completed_at = now()
		WHERE id = $1 AND stack_id = $2 AND completed_at IS NULL AND lease_expires_at > clock_timestamp()
		  AND (dry_run OR epoch = (SELECT lease_epoch FROM pulumi_states WHERE stack_id = $2))
	`, u.ID, u.StackID, status)
	if err == nil && tag.RowsAffected() == 0 {
		return ErrLeaseUnavailable
	}
	return err
}

func (s Store) Renew(ctx context.Context, u Update, duration time.Duration) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	// Acquire the same stack lock as StartUpdate before checking expiry or
	// extending the lease so a new epoch cannot be minted in between.
	if err := lockStack(ctx, tx, u.StackID); err != nil {
		return err
	}
	tag, err := tx.Exec(ctx, `
		UPDATE pulumi_updates SET lease_expires_at = LEAST(clock_timestamp() + $3::bigint * interval '1 second', token_expires_at)
		WHERE id = $1 AND stack_id = $2 AND completed_at IS NULL AND lease_expires_at > clock_timestamp()
		  AND (dry_run OR epoch = (SELECT lease_epoch FROM pulumi_states WHERE stack_id = $2))
	`, u.ID, u.StackID, min(int64(duration/time.Second), int64(leaseDuration/time.Second)))
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errStaleLease
	}
	return tx.Commit(ctx)
}

// ReleaseRunLeases closes every open state update for a run. Finalizers call
// this inside the transaction that updates the run row, which serializes with
// lease creation and leaves cancellation independent of a live writer.
func ReleaseRunLeases(ctx context.Context, exec interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}, runID string) error {
	_, err := exec.Exec(ctx, `
		UPDATE pulumi_updates SET completed_at = now(), status = 'released'
		WHERE run_id = $1 AND completed_at IS NULL
	`, runID)
	return err
}
