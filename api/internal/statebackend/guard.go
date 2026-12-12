// SPDX-License-Identifier: AGPL-3.0-or-later
package statebackend

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/minio/minio-go/v7"
	"github.com/ponack/crucible-iap/internal/storage"
	"github.com/ponack/crucible-iap/internal/vault"
)

// ErrStateMissing is returned when a stack has recorded state history but the
// state object itself cannot be found. Callers must never treat it as empty
// state: applying against nothing recreates or orphans real infrastructure.
var ErrStateMissing = errors.New("state missing")

// RestoreDocURL is where operators find the steps to restore missing state.
const RestoreDocURL = "https://github.com/Forged-in-Feathers-Technology/crucible-iap/blob/main/docs/operator-guide.md#restore-missing-state"

// MissingStateError describes a stack whose state object is gone although its
// history says it once existed. The message carries only the version count,
// the newest serial and its time, and the restore link: it is shown in run
// logs, so it must not name a backend URL, bucket, credential or driver error.
type MissingStateError struct {
	Versions   int
	LastSerial int64
	LastAt     time.Time
}

func (e *MissingStateError) Error() string {
	noun := "versions"
	if e.Versions == 1 {
		noun = "version"
	}
	return fmt.Sprintf("state missing: stack has %d recorded %s, last serial %d at %s; see %s",
		e.Versions, noun, e.LastSerial, e.LastAt.UTC().Format(time.RFC3339), RestoreDocURL)
}

// Unwrap lets callers match the sentinel with errors.Is.
func (e *MissingStateError) Unwrap() error { return ErrStateMissing }

// History summarises a stack's recorded state versions.
type History struct {
	Versions   int
	LastSerial int64
	LastAt     time.Time
	// PurgedAt is when an audited purge last emptied the state, or nil. While
	// set, empty state is the expected answer.
	PurgedAt *time.Time
}

// Check returns nil when empty state is acceptable (no recorded versions, or an
// audited purge) and a *MissingStateError otherwise. A version recorded after
// the purge (an earlier write's async snapshot landing late) does not re-arm
// the guard: only ClearPurgeMarker, called by a real state write, does.
func (h History) Check() error {
	if h.Versions == 0 || h.PurgedAt != nil {
		return nil
	}
	return &MissingStateError{Versions: h.Versions, LastSerial: h.LastSerial, LastAt: h.LastAt}
}

// LoadHistory reads the stack's recorded state versions: the total count plus
// the newest row's serial and time. The newest row is ordered by created_at
// then serial so equal timestamps resolve deterministically.
func LoadHistory(ctx context.Context, pool *pgxpool.Pool, stackID string) (History, error) {
	var h History
	// count(*) OVER () is evaluated before LIMIT, so one row carries both the
	// total and the newest version.
	err := pool.QueryRow(ctx, `
		SELECT count(*) OVER (), serial, created_at
		FROM state_versions
		WHERE stack_id = $1
		ORDER BY created_at DESC, serial DESC
		LIMIT 1
	`, stackID).Scan(&h.Versions, &h.LastSerial, &h.LastAt)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return History{}, fmt.Errorf("load state history: %w", err)
	}
	// A missing stack row means no marker.
	err = pool.QueryRow(ctx, `SELECT state_purged_at FROM stacks WHERE id = $1`, stackID).Scan(&h.PurgedAt)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return History{}, fmt.Errorf("load state purge marker: %w", err)
	}
	return h, nil
}

// MarkPurged records a deliberate purge of the stack's state and returns the
// stack's org id for the audit event. Call it only after the state object was
// deleted: if it fails, reads keep failing closed (409) until the delete is
// retried. state_versions rows are left alone so history stays visible.
func MarkPurged(ctx context.Context, pool *pgxpool.Pool, stackID string) (orgID string, err error) {
	err = pool.QueryRow(ctx, `
		UPDATE stacks SET state_purged_at = now() WHERE id = $1 RETURNING org_id
	`, stackID).Scan(&orgID)
	if err != nil {
		return "", fmt.Errorf("mark state purged: %w", err)
	}
	return orgID, nil
}

// ClearPurgeMarker re-arms the guard after a successful state write.
func ClearPurgeMarker(ctx context.Context, pool *pgxpool.Pool, stackID string) error {
	_, err := pool.Exec(ctx, `
		UPDATE stacks SET state_purged_at = NULL WHERE id = $1 AND state_purged_at IS NOT NULL
	`, stackID)
	if err != nil {
		return fmt.Errorf("clear state purge marker: %w", err)
	}
	return nil
}

// Fetcher returns the raw state object for a stack, or ErrNotFound when no
// state object exists.
type Fetcher func(ctx context.Context, stackID string) ([]byte, error)

// Reader is the single guarded read path for state objects (D-06).
type Reader struct {
	pool  *pgxpool.Pool
	fetch Fetcher
}

// NewReader builds a Reader over the stack's external backend when one is
// configured, falling back to the built-in object store.
func NewReader(pool *pgxpool.Pool, store *storage.Client, v *vault.Vault) *Reader {
	return &Reader{pool: pool, fetch: func(ctx context.Context, stackID string) ([]byte, error) {
		b, err := Resolve(ctx, pool, v, stackID)
		if err != nil && !IsNoOverride(err) {
			return nil, err
		}
		if err == nil {
			rc, gerr := b.GetState(ctx, stackID)
			if gerr != nil {
				return nil, gerr
			}
			defer rc.Close()
			return io.ReadAll(rc)
		}
		return fetchFromStore(ctx, store, stackID)
	}}
}

// NewReaderWithFetcher builds a Reader around an injected fetch. It lets tests
// and the validation worker supply their own object source.
func NewReaderWithFetcher(pool *pgxpool.Pool, f Fetcher) *Reader {
	return &Reader{pool: pool, fetch: f}
}

func fetchFromStore(ctx context.Context, store *storage.Client, stackID string) ([]byte, error) {
	obj, err := store.GetState(ctx, stackID)
	if err != nil {
		if isMinioNotFound(err) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	defer obj.Close()
	// GetObject is lazy: the request happens on the first Read, so a missing
	// object surfaces here, not above.
	data, err := io.ReadAll(obj)
	if err != nil {
		if isMinioNotFound(err) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return data, nil
}

// isMinioNotFound reports whether err is MinIO's "no such object" response.
func isMinioNotFound(err error) bool {
	return minio.ToErrorResponse(err).Code == "NoSuchKey"
}

// Read returns the stack's state bytes. It returns nil, nil only when no state
// object exists and the stack has no recorded history (a first run); when
// history exists it returns a *MissingStateError, and when the history lookup
// itself fails it returns an error rather than empty state (fail closed).
func (r *Reader) Read(ctx context.Context, stackID string) ([]byte, error) {
	return readGuarded(ctx, stackID, r.fetch, func(ctx context.Context, id string) (History, error) {
		return LoadHistory(ctx, r.pool, id)
	})
}

func readGuarded(ctx context.Context, stackID string, fetch Fetcher,
	history func(ctx context.Context, stackID string) (History, error)) ([]byte, error) {
	data, err := fetch(ctx, stackID)
	if err == nil {
		return data, nil
	}
	if !IsNotFound(err) {
		return nil, fmt.Errorf("read state: %w", err)
	}
	h, herr := history(ctx, stackID)
	if herr != nil {
		return nil, fmt.Errorf("read state: %w", herr)
	}
	if cerr := h.Check(); cerr != nil {
		return nil, cerr
	}
	return nil, nil
}
