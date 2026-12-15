// SPDX-License-Identifier: AGPL-3.0-or-later

package pulumistate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	backendURLKey  = "PULUMI_BACKEND_URL"
	stackNameKey   = "CRUCIBLE_PULUMI_STACK"
	modeManaged    = "managed"
	modeExternal   = "external"
	noStateMarker  = int64(-1)
	applyPhaseName = "apply"
)

var (
	errBackendSource = errors.New("a variable source for this stack could not be loaded, so the Pulumi backend cannot be determined; fix the source and start a new run")
	errFreshPreview  = errors.New("the Pulumi backend or stack selection differs from the preview; start a new run")
	errDispatched    = errors.New("this apply was already handed to a runner; start a new run")
	errSwitchPending = errors.New("this run would change the stack's Pulumi backend; review the change on the stack's State tab, then start a new run")
)

// EnvSource is one variable source and whether it loaded.
type EnvSource struct {
	Env []string
	Err error
}

// Selection is the backend a job's effective environment asks for.
type Selection struct {
	URL       string // empty selects Crucible-held state
	CustomKey bool
}

// Select resolves the effective backend from sources ordered from lowest to
// highest precedence. A source that failed to load is an error unless a higher
// one already decided the value.
func Select(sources ...EnvSource) (Selection, error) {
	url, err := effective(sources, backendURLKey)
	if err != nil {
		return Selection{}, err
	}
	name, err := effective(sources, stackNameKey)
	if err != nil {
		return Selection{}, err
	}
	if strings.TrimSpace(url) == "" {
		url = ""
	}
	return Selection{URL: url, CustomKey: name != ""}, nil
}

func effective(sources []EnvSource, key string) (string, error) {
	for i := len(sources) - 1; i >= 0; i-- {
		env := sources[i].Env
		for j := len(env) - 1; j >= 0; j-- {
			if value, ok := strings.CutPrefix(env[j], key+"="); ok {
				return value, nil
			}
		}
		if sources[i].Err != nil {
			return "", errBackendSource
		}
	}
	return "", nil
}

// Dispatch is one job about to be handed to a runner.
type Dispatch struct {
	StackID, RunID, Phase string
	Selection             Selection
	// Expires is when the job credential lapses. It bounds, but never ends, the
	// reservation held by an external apply.
	Expires time.Time
}

type backend struct {
	mode        string
	fingerprint *string
	custom      bool
}

func (b backend) same(mode *string, fingerprint *string) bool {
	return mode != nil && *mode == b.mode && equalPtr(fingerprint, b.fingerprint)
}

func equalPtr[T comparable](a, b *T) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func requested(s Selection) backend {
	if s.URL == "" {
		return backend{mode: modeManaged, custom: s.CustomKey}
	}
	sum := sha256.Sum256([]byte(s.URL))
	fingerprint := hex.EncodeToString(sum[:])
	return backend{mode: modeExternal, fingerprint: &fingerprint, custom: s.CustomKey}
}

type stackBackend struct {
	mode, fingerprint         *string
	epoch                     int64
	approvedMode, approvedFP  *string
	approvedRev, approvedEpoc *int64
	externalAt                *time.Time

	revision           int64 // noStateMarker without a managed checkpoint
	resources, pending int
	source             string
	updatedAt          *time.Time
}

type runBinding struct {
	mode, fingerprint *string
	epoch             *int64
	custom            *bool
	reserved          bool
}

// PrepareDispatch decides whether a Pulumi job may start and records what it was
// allowed to use. It reports whether the job uses Crucible-held state.
func PrepareDispatch(ctx context.Context, pool *pgxpool.Pool, d Dispatch) (bool, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	if err := lockStack(ctx, tx, d.StackID); err != nil {
		return false, err
	}
	stack, run, err := loadDispatch(ctx, tx, d.StackID, d.RunID)
	if err != nil {
		return false, err
	}
	want := requested(d.Selection)
	if d.Phase == applyPhaseName {
		err = authorizeApply(ctx, tx, d, stack, run, want)
	} else {
		err = authorizePreview(ctx, tx, d, stack, run, want)
	}
	// A refused switch still commits its proposal for the operator.
	if err != nil && !errors.Is(err, errSwitchPending) {
		return false, err
	}
	if commitErr := tx.Commit(ctx); commitErr != nil {
		return false, commitErr
	}
	return want.mode == modeManaged, err
}

func loadDispatch(ctx context.Context, tx pgx.Tx, stackID, runID string) (stackBackend, runBinding, error) {
	var s stackBackend
	var r runBinding
	err := tx.QueryRow(ctx, `
		SELECT pulumi_backend_mode, pulumi_backend_fingerprint, pulumi_backend_epoch, pulumi_approved_mode,
		       pulumi_approved_fingerprint, pulumi_approved_revision, pulumi_approved_epoch, pulumi_external_backend_at
		FROM stacks WHERE id = $1
	`, stackID).Scan(&s.mode, &s.fingerprint, &s.epoch, &s.approvedMode, &s.approvedFP, &s.approvedRev,
		&s.approvedEpoc, &s.externalAt)
	if err != nil {
		return s, r, err
	}
	s.revision = noStateMarker
	err = tx.QueryRow(ctx, `
		SELECT revision, resource_count, pending_ops, source, updated_at FROM pulumi_states WHERE stack_id = $1 FOR UPDATE
	`, stackID).Scan(&s.revision, &s.resources, &s.pending, &s.source, &s.updatedAt)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return s, r, err
	}
	err = tx.QueryRow(ctx, `
		SELECT pulumi_dispatch_mode, pulumi_dispatch_fingerprint, pulumi_dispatch_epoch, pulumi_custom_stack_name,
		       pulumi_dispatch_expires_at IS NOT NULL
		FROM runs WHERE id = $1 AND stack_id = $2 FOR UPDATE
	`, runID, stackID).Scan(&r.mode, &r.fingerprint, &r.epoch, &r.custom, &r.reserved)
	return s, r, err
}

func (r runBinding) matches(want backend, epoch int64) bool {
	return want.same(r.mode, r.fingerprint) && r.epoch != nil && *r.epoch == epoch &&
		r.custom != nil && *r.custom == want.custom
}

// authorizeApply never changes the backend: it must be the previewed one.
func authorizeApply(ctx context.Context, tx pgx.Tx, d Dispatch, s stackBackend, r runBinding, want backend) error {
	if !r.matches(want, s.epoch) {
		return errFreshPreview
	}
	if r.reserved {
		return errDispatched
	}
	if err := stateBusy(ctx, tx, d.StackID); err != nil {
		return err
	}
	if want.mode != modeExternal {
		return nil
	}
	_, err := tx.Exec(ctx, `UPDATE runs SET pulumi_dispatch_expires_at = $2 WHERE id = $1`, d.RunID, d.Expires)
	if err != nil {
		return err
	}
	return markExternal(ctx, tx, d.StackID)
}

func authorizePreview(ctx context.Context, tx pgx.Tx, d Dispatch, s stackBackend, r runBinding, want backend) error {
	if r.mode != nil {
		if r.matches(want, s.epoch) {
			return nil
		}
		return errFreshPreview
	}
	epoch, err := settleBackend(ctx, tx, d, s, want)
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE runs SET pulumi_dispatch_mode = $2, pulumi_dispatch_fingerprint = $3, pulumi_dispatch_epoch = $4,
		  pulumi_custom_stack_name = $5
		WHERE id = $1
	`, d.RunID, want.mode, want.fingerprint, epoch, want.custom); err != nil {
		return err
	}
	if want.mode == modeExternal {
		return markExternal(ctx, tx, d.StackID)
	}
	return nil
}

func markExternal(ctx context.Context, tx pgx.Tx, stackID string) error {
	_, err := tx.Exec(ctx, `UPDATE stacks SET pulumi_external_backend_at = clock_timestamp() WHERE id = $1`, stackID)
	return err
}

// needsApproval reports whether moving to want could abandon or revive state.
func (s stackBackend) needsApproval(want backend) bool {
	if s.mode == nil {
		return want.mode == modeExternal && (s.resources > 0 || s.pending > 0)
	}
	switch {
	case *s.mode == modeExternal && want.mode == modeManaged:
		return !s.refreshedSinceExternal()
	case *s.mode == modeManaged:
		return s.resources > 0 || s.pending > 0
	default:
		return true // one external destination to another
	}
}

// refreshedSinceExternal means an administrator uploaded or adopted the managed
// checkpoint after the external backend was last used.
func (s stackBackend) refreshedSinceExternal() bool {
	return (s.source == "uploaded" || s.source == "adopted") &&
		s.updatedAt != nil && s.externalAt != nil && s.updatedAt.After(*s.externalAt)
}

func (s stackBackend) approved(want backend) bool {
	return want.same(s.approvedMode, s.approvedFP) &&
		equalPtr(s.approvedEpoc, &s.epoch) && equalPtr(s.approvedRev, &s.revision)
}

// settleBackend makes want the stack's backend and returns its epoch.
func settleBackend(ctx context.Context, tx pgx.Tx, d Dispatch, s stackBackend, want backend) (int64, error) {
	if want.same(s.mode, s.fingerprint) {
		return s.epoch, nil
	}
	gated := s.needsApproval(want)
	if s.mode != nil || gated {
		if err := stateBusy(ctx, tx, d.StackID); err != nil {
			return 0, err
		}
	}
	if gated && !s.approved(want) {
		if err := proposeSwitch(ctx, tx, d, s, want); err != nil {
			return 0, err
		}
		return 0, errSwitchPending
	}
	epoch := s.epoch
	if s.mode != nil || gated {
		epoch++
	}
	if _, err := tx.Exec(ctx, `
		UPDATE stacks SET pulumi_backend_mode = $2, pulumi_backend_fingerprint = $3, pulumi_backend_epoch = $4,
		  pulumi_approved_mode = NULL, pulumi_approved_fingerprint = NULL, pulumi_approved_revision = NULL,
		  pulumi_approved_epoch = NULL
		WHERE id = $1
	`, d.StackID, want.mode, want.fingerprint, epoch); err != nil {
		return 0, err
	}
	_, err := tx.Exec(ctx, `DELETE FROM pulumi_backend_switch_requests WHERE stack_id = $1`, d.StackID)
	return epoch, err
}

// proposeSwitch keeps one proposal per stack. An identical retry keeps its ID.
func proposeSwitch(ctx context.Context, tx pgx.Tx, d Dispatch, s stackBackend, want backend) error {
	if _, err := tx.Exec(ctx, `
		DELETE FROM pulumi_backend_switch_requests WHERE stack_id = $1
		  AND (target_mode, target_fingerprint, source_epoch, expected_revision)
		      IS DISTINCT FROM ($2::text, $3::text, $4::bigint, $5::bigint)
	`, d.StackID, want.mode, want.fingerprint, s.epoch, s.revision); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO pulumi_backend_switch_requests
		  (stack_id, requested_by_run_id, target_mode, target_fingerprint, source_epoch, expected_revision)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (stack_id) DO UPDATE SET requested_by_run_id = EXCLUDED.requested_by_run_id
	`, d.StackID, d.RunID, want.mode, want.fingerprint, s.epoch, s.revision)
	return err
}

// FinishDispatch releases an external apply's reservation. Call it only with
// evidence that the runner stopped or never started.
func FinishDispatch(ctx context.Context, pool *pgxpool.Pool, runID string) error {
	_, err := pool.Exec(ctx, `
		UPDATE runs SET pulumi_dispatch_finished_at = clock_timestamp()
		WHERE id = $1 AND pulumi_dispatch_expires_at IS NOT NULL AND pulumi_dispatch_finished_at IS NULL
	`, runID)
	return err
}

// lockDispatched takes the stack lock for a managed route and checks the job's
// backend under it.
func lockDispatched(ctx context.Context, tx pgx.Tx, job *jobIdentity) error {
	if err := lockStack(ctx, tx, job.StackID); err != nil {
		return err
	}
	return checkDispatch(ctx, tx, job)
}

// MarkRefused keeps a run the gate turned away before it ever started out of
// the stack's history, so it cannot later make state look missing.
func MarkRefused(ctx context.Context, pool *pgxpool.Pool, runID string) error {
	_, err := pool.Exec(ctx, `
		UPDATE runs SET pulumi_blocked_at = now()
		WHERE id = $1 AND pulumi_dispatch_mode IS NULL AND approved_at IS NULL
	`, runID)
	return err
}

// checkDispatch holds a managed route to the backend the job was given. The
// caller holds the stack lock.
func checkDispatch(ctx context.Context, tx pgx.Tx, job *jobIdentity) error {
	var current bool
	err := tx.QueryRow(ctx, `
		SELECT (r.pulumi_dispatch_mode = 'managed' AND r.pulumi_dispatch_epoch = s.pulumi_backend_epoch) IS TRUE
		FROM runs r JOIN stacks s ON s.id = r.stack_id WHERE r.id = $1 AND s.id = $2
	`, job.RunID, job.StackID).Scan(&current)
	if err != nil {
		return err
	}
	if !current {
		return errInactiveRun
	}
	return nil
}
