// SPDX-License-Identifier: AGPL-3.0-or-later
package stacks

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/ponack/crucible-iap/internal/statebackend"
	"github.com/ponack/crucible-iap/internal/testutil"
)

func historyOf(n int) statebackend.History {
	return statebackend.History{Versions: n, LastSerial: 7, LastAt: time.Unix(1700000000, 0)}
}

func TestStateSwitchWarning_NoHistoryIsEmpty(t *testing.T) {
	if got := stateSwitchWarning(statebackend.History{}, nil, false); got != "" {
		t.Fatalf("want empty, got %q", got)
	}
	if got := stateSwitchWarning(statebackend.History{}, nil, true); got != "" {
		t.Fatalf("want empty on removal, got %q", got)
	}
}

func TestStateSwitchWarning_PurgedIsEmpty(t *testing.T) {
	h := historyOf(4)
	purged := time.Now()
	h.PurgedAt = &purged
	if got := stateSwitchWarning(h, nil, false); got != "" {
		t.Fatalf("want empty after audited purge, got %q", got)
	}
}

func TestStateSwitchWarning_SingularAndPlural(t *testing.T) {
	one := stateSwitchWarning(historyOf(1), nil, false)
	if !strings.Contains(one, "1 recorded state version. ") {
		t.Fatalf("singular wording missing: %q", one)
	}
	three := stateSwitchWarning(historyOf(3), nil, false)
	if !strings.Contains(three, "3 recorded state versions. ") {
		t.Fatalf("plural wording missing: %q", three)
	}
}

func TestStateSwitchWarning_Wording(t *testing.T) {
	added := stateSwitchWarning(historyOf(2), nil, false)
	if !strings.Contains(added, "to the new backend before the next run") {
		t.Fatalf("new-backend wording missing: %q", added)
	}
	removed := stateSwitchWarning(historyOf(2), nil, true)
	if !strings.Contains(removed, "built-in storage") || strings.Contains(removed, "new backend") {
		t.Fatalf("removal wording wrong: %q", removed)
	}
	for _, w := range []string{added, removed} {
		if !strings.Contains(w, `"state missing"`) {
			t.Fatalf("missing the state missing hint: %q", w)
		}
	}
}

func TestStateSwitchWarning_HistoryErrorHasNoCount(t *testing.T) {
	got := stateSwitchWarning(historyOf(9), errors.New("boom"), false)
	if got == "" {
		t.Fatal("history error must still warn")
	}
	if strings.Contains(got, "9") || strings.Contains(got, "boom") {
		t.Fatalf("must not leak count or error: %q", got)
	}
	if !strings.Contains(got, "Copy its current state") {
		t.Fatalf("advice missing: %q", got)
	}
}

func TestStateSwitchWarning_ContainsRestoreURL(t *testing.T) {
	for _, removing := range []bool{false, true} {
		if got := stateSwitchWarning(historyOf(2), nil, removing); !strings.Contains(got, statebackend.RestoreDocURL) {
			t.Fatalf("removing=%v: restore URL missing: %q", removing, got)
		}
	}
	if got := stateSwitchWarning(historyOf(2), errors.New("x"), false); !strings.Contains(got, statebackend.RestoreDocURL) {
		t.Fatalf("restore URL missing on history error: %q", got)
	}
}

// backendFixture seeds an org and stack with an external backend row (the
// config bytes are a placeholder; Delete never decrypts).
func backendFixture(t *testing.T, h *Handler) (stackID, orgID string) {
	t.Helper()
	orgID = testutil.InsertOrg(t, h.pool)
	stackID = testutil.InsertStack(t, h.pool, orgID)
	if _, err := h.pool.Exec(context.Background(), `
		INSERT INTO stack_state_backends (stack_id, org_id, provider, config_enc)
		VALUES ($1, $2, 's3', $3)
	`, stackID, orgID, []byte("placeholder")); err != nil {
		t.Fatal(err)
	}
	return stackID, orgID
}

func callDeleteBackend(t *testing.T, h *Handler, stackID, orgID string) (*httptest.ResponseRecorder, error) {
	t.Helper()
	e := echo.New()
	rec := httptest.NewRecorder()
	c := e.NewContext(httptest.NewRequest(http.MethodDelete, "/", nil), rec)
	c.SetParamNames("id")
	c.SetParamValues(stackID)
	c.Set("orgID", orgID)
	c.Set("userID", uuid.New().String())
	return rec, h.DeleteStateBackend(c)
}

func TestDeleteStateBackend_WarnsWhenHistory(t *testing.T) {
	h := &Handler{pool: testutil.Pool(t)}
	stackID, orgID := backendFixture(t, h)
	id := uuid.New().String()
	if _, err := h.pool.Exec(context.Background(), `
		INSERT INTO state_versions (id, stack_id, serial, storage_key, resource_count)
		VALUES ($1, $2, 3, $3, 1)
	`, id, stackID, stackID+"/versions/"+id+".json"); err != nil {
		t.Fatal(err)
	}

	rec, err := callDeleteBackend(t, h, stackID, orgID)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", rec.Code)
	}
	body := rec.Body.String()
	for _, want := range []string{`"warning"`, "1 recorded state version", statebackend.RestoreDocURL} {
		if !strings.Contains(body, want) {
			t.Fatalf("body missing %q: %s", want, body)
		}
	}

	// The handler removes the override only; history and purge marker stay.
	var versions int
	var purged *time.Time
	if err := h.pool.QueryRow(context.Background(),
		`SELECT (SELECT count(*) FROM state_versions WHERE stack_id = $1),
		        (SELECT state_purged_at FROM stacks WHERE id = $1)`, stackID).Scan(&versions, &purged); err != nil {
		t.Fatal(err)
	}
	if versions != 1 || purged != nil {
		t.Fatalf("state touched: versions=%d purged=%v", versions, purged)
	}
}

func TestDeleteStateBackend_NoContentWithoutHistory(t *testing.T) {
	h := &Handler{pool: testutil.Pool(t)}
	stackID, orgID := backendFixture(t, h)

	rec, err := callDeleteBackend(t, h, stackID, orgID)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusNoContent {
		t.Fatalf("want 204, got %d", rec.Code)
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("204 must have no body, got %q", rec.Body.String())
	}
}
