// SPDX-License-Identifier: AGPL-3.0-or-later
package statebackend

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/minio/minio-go/v7"
	"github.com/ponack/crucible-iap/internal/testutil"
)

var errBoom = errors.New("boom secret-bucket-url")

func fetchOK(data []byte) Fetcher {
	return func(context.Context, string) ([]byte, error) { return data, nil }
}

func fetchErr(err error) Fetcher {
	return func(context.Context, string) ([]byte, error) { return nil, err }
}

func historyOf(h History, err error) func(context.Context, string) (History, error) {
	return func(context.Context, string) (History, error) { return h, err }
}

func TestReadGuarded_PresentObjectNeverTouchesHistory(t *testing.T) {
	called := false
	hist := func(context.Context, string) (History, error) {
		called = true
		return History{}, nil
	}
	got, err := readGuarded(context.Background(), "s1", fetchOK([]byte(`{"serial":3}`)), hist)
	if err != nil || string(got) != `{"serial":3}` {
		t.Fatalf("got %q, %v", got, err)
	}
	if called {
		t.Fatal("history must not be consulted when the object exists")
	}
}

func TestReadGuarded_AbsentNoHistoryIsEmpty(t *testing.T) {
	got, err := readGuarded(context.Background(), "s1", fetchErr(ErrNotFound), historyOf(History{}, nil))
	if got != nil || err != nil {
		t.Fatalf("want nil, nil; got %q, %v", got, err)
	}
}

func TestReadGuarded_AbsentWithHistoryIsMissing(t *testing.T) {
	at := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	h := History{Versions: 2, LastSerial: 41, LastAt: at}
	got, err := readGuarded(context.Background(), "s1", fetchErr(ErrNotFound), historyOf(h, nil))
	if got != nil {
		t.Fatalf("want nil data, got %q", got)
	}
	if !errors.Is(err, ErrStateMissing) {
		t.Fatalf("want ErrStateMissing, got %v", err)
	}
	msg := err.Error()
	for _, want := range []string{"2 recorded versions,", "last serial 41", "2026-03-04T05:06:07Z", RestoreDocURL} {
		if !strings.Contains(msg, want) {
			t.Errorf("message %q missing %q", msg, want)
		}
	}
}

func TestReadGuarded_WrappedNotFoundStillGuarded(t *testing.T) {
	wrapped := errors.Join(errors.New("backend"), ErrNotFound)
	_, err := readGuarded(context.Background(), "s1", fetchErr(wrapped),
		historyOf(History{Versions: 1, LastSerial: 1, LastAt: time.Now()}, nil))
	if !errors.Is(err, ErrStateMissing) {
		t.Fatalf("want ErrStateMissing, got %v", err)
	}
}

func TestMissingStateError_SingularNoun(t *testing.T) {
	e := &MissingStateError{Versions: 1, LastSerial: 7, LastAt: time.Unix(0, 0)}
	if !strings.Contains(e.Error(), "1 recorded version,") {
		t.Fatalf("singular noun expected: %s", e.Error())
	}
	if strings.Contains(e.Error(), "versions") {
		t.Fatalf("plural leaked into singular message: %s", e.Error())
	}
}

func TestReadGuarded_HistoryErrorFailsClosed(t *testing.T) {
	got, err := readGuarded(context.Background(), "s1", fetchErr(ErrNotFound), historyOf(History{}, errBoom))
	if err == nil || got != nil {
		t.Fatalf("want error and nil data; got %q, %v", got, err)
	}
	if errors.Is(err, ErrStateMissing) {
		t.Fatal("a failed lookup is not a missing-state verdict")
	}
}

func TestReadGuarded_OtherFetchErrorsPropagate(t *testing.T) {
	got, err := readGuarded(context.Background(), "s1", fetchErr(errBoom), historyOf(History{}, nil))
	if got != nil || !errors.Is(err, errBoom) {
		t.Fatalf("want wrapped errBoom; got %q, %v", got, err)
	}
}

func TestIsMinioNotFound(t *testing.T) {
	if !isMinioNotFound(minio.ErrorResponse{Code: "NoSuchKey"}) {
		t.Error("NoSuchKey must be not-found")
	}
	if isMinioNotFound(minio.ErrorResponse{Code: "AccessDenied"}) {
		t.Error("AccessDenied must not be not-found")
	}
	if isMinioNotFound(errBoom) {
		t.Error("a plain error must not be not-found")
	}
}

// seedVersions inserts state_versions rows with explicit created_at values.
func seedVersions(t *testing.T, pool *pgxpool.Pool, stackID string, rows map[int64]time.Time) {
	t.Helper()
	for serial, at := range rows {
		id := uuid.New().String()
		if _, err := pool.Exec(context.Background(), `
			INSERT INTO state_versions (id, stack_id, serial, storage_key, resource_count, created_at)
			VALUES ($1, $2, $3, $4, 0, $5)
		`, id, stackID, serial, stackID+"/versions/"+id+".json", at); err != nil {
			t.Fatalf("seed state_versions: %v", err)
		}
	}
}

func TestLoadHistory_NoRows(t *testing.T) {
	pool := testutil.Pool(t)
	stackID := testutil.InsertStack(t, pool, testutil.InsertOrg(t, pool))
	h, err := LoadHistory(context.Background(), pool, stackID)
	if err != nil {
		t.Fatal(err)
	}
	if h.Versions != 0 {
		t.Fatalf("want 0 versions, got %+v", h)
	}
	if h.Check() != nil {
		t.Fatal("no history must pass the check")
	}
}

func TestLoadHistory_ThreeRowsNewestWins(t *testing.T) {
	pool := testutil.Pool(t)
	stackID := testutil.InsertStack(t, pool, testutil.InsertOrg(t, pool))
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	seedVersions(t, pool, stackID, map[int64]time.Time{
		1: base,
		2: base.Add(2 * time.Hour),
		3: base.Add(time.Hour),
	})
	h, err := LoadHistory(context.Background(), pool, stackID)
	if err != nil {
		t.Fatal(err)
	}
	if h.Versions != 3 || h.LastSerial != 2 || !h.LastAt.Equal(base.Add(2*time.Hour)) {
		t.Fatalf("unexpected history %+v", h)
	}
	if h.Check() == nil {
		t.Fatal("history must fail the check")
	}
}

func TestLoadHistory_EqualTimestampsHigherSerialWins(t *testing.T) {
	pool := testutil.Pool(t)
	stackID := testutil.InsertStack(t, pool, testutil.InsertOrg(t, pool))
	at := time.Date(2026, 2, 2, 2, 2, 2, 0, time.UTC)
	seedVersions(t, pool, stackID, map[int64]time.Time{5: at, 9: at})
	h, err := LoadHistory(context.Background(), pool, stackID)
	if err != nil {
		t.Fatal(err)
	}
	if h.Versions != 2 || h.LastSerial != 9 {
		t.Fatalf("unexpected history %+v", h)
	}
}

func TestCheck_PurgedHistoryPasses(t *testing.T) {
	now := time.Now()
	h := History{Versions: 3, LastSerial: 3, LastAt: now, PurgedAt: &now}
	if err := h.Check(); err != nil {
		t.Fatalf("an audited purge must permit empty state, got %v", err)
	}
}

func TestCheck_UnpurgedHistoryFails(t *testing.T) {
	h := History{Versions: 3, LastSerial: 3, LastAt: time.Now()}
	var me *MissingStateError
	if err := h.Check(); !errors.As(err, &me) {
		t.Fatalf("want *MissingStateError, got %v", err)
	}
}

func TestMarkPurged_ReturnsOrgAndSetsMarker(t *testing.T) {
	pool := testutil.Pool(t)
	orgID := testutil.InsertOrg(t, pool)
	stackID := testutil.InsertStack(t, pool, orgID)
	seedVersions(t, pool, stackID, map[int64]time.Time{1: time.Now().Add(-time.Hour)})

	got, err := MarkPurged(context.Background(), pool, stackID)
	if err != nil {
		t.Fatal(err)
	}
	if got != orgID {
		t.Fatalf("want org %s, got %s", orgID, got)
	}
	h, err := LoadHistory(context.Background(), pool, stackID)
	if err != nil {
		t.Fatal(err)
	}
	if h.PurgedAt == nil || h.Versions != 1 {
		t.Fatalf("marker set and history kept expected, got %+v", h)
	}
	if h.Check() != nil {
		t.Fatal("purged stack must permit empty state")
	}
}

func TestClearPurgeMarker_ReArmsGuard(t *testing.T) {
	pool := testutil.Pool(t)
	stackID := testutil.InsertStack(t, pool, testutil.InsertOrg(t, pool))
	seedVersions(t, pool, stackID, map[int64]time.Time{1: time.Now().Add(-time.Hour)})
	ctx := context.Background()
	if _, err := MarkPurged(ctx, pool, stackID); err != nil {
		t.Fatal(err)
	}
	if err := ClearPurgeMarker(ctx, pool, stackID); err != nil {
		t.Fatal(err)
	}
	h, err := LoadHistory(ctx, pool, stackID)
	if err != nil {
		t.Fatal(err)
	}
	if h.Check() == nil {
		t.Fatal("a write after a purge must re-arm the guard")
	}
}

func TestCheck_SnapshotAfterPurgeStaysDisarmed(t *testing.T) {
	pool := testutil.Pool(t)
	stackID := testutil.InsertStack(t, pool, testutil.InsertOrg(t, pool))
	ctx := context.Background()
	if _, err := MarkPurged(ctx, pool, stackID); err != nil {
		t.Fatal(err)
	}
	// An earlier write's async snapshot lands after the purge.
	seedVersions(t, pool, stackID, map[int64]time.Time{4: time.Now().Add(time.Minute)})
	h, err := LoadHistory(ctx, pool, stackID)
	if err != nil {
		t.Fatal(err)
	}
	if h.Versions != 1 || h.Check() != nil {
		t.Fatalf("a late snapshot must not re-arm the guard, got %+v / %v", h, h.Check())
	}
}
