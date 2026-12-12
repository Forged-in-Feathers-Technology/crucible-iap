// SPDX-License-Identifier: AGPL-3.0-or-later
package stacks

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/ponack/crucible-iap/internal/testutil"
)

func TestPulumiBackendWarning_NonPulumiIsEmpty(t *testing.T) {
	for _, tool := range []string{"opentofu", "terraform", "ansible", "terragrunt"} {
		if got := pulumiBackendWarning(tool, false, nil); got != "" {
			t.Fatalf("%s: want empty, got %q", tool, got)
		}
		if got := pulumiBackendWarning(tool, false, errors.New("x")); got != "" {
			t.Fatalf("%s: want empty on lookup error, got %q", tool, got)
		}
	}
}

func TestPulumiBackendWarning_MissingNamesVarAndDoc(t *testing.T) {
	got := pulumiBackendWarning("pulumi", false, nil)
	for _, want := range []string{"PULUMI_BACKEND_URL", PulumiBackendDocURL, "external secret store"} {
		if !strings.Contains(got, want) {
			t.Fatalf("warning missing %q: %q", want, got)
		}
	}
}

func TestPulumiBackendWarning_PresentIsEmpty(t *testing.T) {
	if got := pulumiBackendWarning("pulumi", true, nil); got != "" {
		t.Fatalf("want empty, got %q", got)
	}
}

func TestPulumiBackendWarning_LookupErrorDegrades(t *testing.T) {
	got := pulumiBackendWarning("pulumi", true, errors.New("secret detail"))
	if !strings.HasPrefix(got, "Crucible could not check") {
		t.Fatalf("want could-not-check text, got %q", got)
	}
	if strings.Contains(got, "secret detail") || !strings.Contains(got, PulumiBackendDocURL) {
		t.Fatalf("must not leak the error and must link the doc: %q", got)
	}
}

func pulumiStack(t *testing.T, h *Handler, tool string) (stackID, orgID string) {
	t.Helper()
	orgID = testutil.InsertOrg(t, h.pool)
	stackID = testutil.InsertStack(t, h.pool, orgID)
	if _, err := h.pool.Exec(context.Background(), `UPDATE stacks SET tool = $2 WHERE id = $1`, stackID, tool); err != nil {
		t.Fatal(err)
	}
	return stackID, orgID
}

func addStackEnv(t *testing.T, h *Handler, stackID, orgID, name string) {
	t.Helper()
	if _, err := h.pool.Exec(context.Background(), `
		INSERT INTO stack_env_vars (stack_id, org_id, name, value_enc) VALUES ($1, $2, $3, $4)
	`, stackID, orgID, name, []byte("placeholder")); err != nil {
		t.Fatal(err)
	}
}

func addSetVar(t *testing.T, h *Handler, stackID, orgID, name string) {
	t.Helper()
	ctx := context.Background()
	var setID string
	if err := h.pool.QueryRow(ctx, `
		INSERT INTO variable_sets (org_id, name) VALUES ($1, 'set-' || gen_random_uuid()::text) RETURNING id
	`, orgID).Scan(&setID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.pool.Exec(ctx, `
		INSERT INTO variable_set_vars (variable_set_id, org_id, name, value_enc) VALUES ($1, $2, $3, $4)
	`, setID, orgID, name, []byte("placeholder")); err != nil {
		t.Fatal(err)
	}
	if _, err := h.pool.Exec(ctx, `
		INSERT INTO stack_variable_sets (stack_id, variable_set_id, org_id) VALUES ($1, $2, $3)
	`, stackID, setID, orgID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = h.pool.Exec(ctx, `DELETE FROM variable_sets WHERE id = $1`, setID) })
}

// getWarning reads the stack through the Get handler and returns its warning.
func getWarning(t *testing.T, h *Handler, stackID, orgID string) string {
	t.Helper()
	e := echo.New()
	rec := httptest.NewRecorder()
	c := e.NewContext(httptest.NewRequest(http.MethodGet, "/", nil), rec)
	c.SetParamNames("id")
	c.SetParamValues(stackID)
	c.Set("orgID", orgID)
	c.Set("userID", uuid.New().String())
	if err := h.Get(c); err != nil {
		t.Fatal(err)
	}
	if rec.Code != http.StatusOK {
		t.Fatalf("want 200, got %d", rec.Code)
	}
	var out struct {
		Warning string `json:"warning"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	return out.Warning
}

func TestStackWarning_PulumiWithoutEnvWarns(t *testing.T) {
	h := &Handler{pool: testutil.Pool(t)}
	stackID, orgID := pulumiStack(t, h, "pulumi")
	got := getWarning(t, h, stackID, orgID)
	if !strings.Contains(got, "PULUMI_BACKEND_URL") || !strings.Contains(got, PulumiBackendDocURL) {
		t.Fatalf("want the backend warning, got %q", got)
	}
}

func TestStackWarning_StackEnvClears(t *testing.T) {
	h := &Handler{pool: testutil.Pool(t)}
	stackID, orgID := pulumiStack(t, h, "pulumi")
	addStackEnv(t, h, stackID, orgID, "PULUMI_BACKEND_URL")
	if got := getWarning(t, h, stackID, orgID); got != "" {
		t.Fatalf("want no warning, got %q", got)
	}
}

func TestStackWarning_VariableSetClears(t *testing.T) {
	h := &Handler{pool: testutil.Pool(t)}
	stackID, orgID := pulumiStack(t, h, "pulumi")
	addSetVar(t, h, stackID, orgID, "PULUMI_BACKEND_URL")
	if got := getWarning(t, h, stackID, orgID); got != "" {
		t.Fatalf("want no warning, got %q", got)
	}
}

func TestStackWarning_LowercaseNameDoesNotClear(t *testing.T) {
	h := &Handler{pool: testutil.Pool(t)}
	stackID, orgID := pulumiStack(t, h, "pulumi")
	addStackEnv(t, h, stackID, orgID, "pulumi_backend_url")
	if got := getWarning(t, h, stackID, orgID); got == "" {
		t.Fatal("a lowercase name must not suppress the warning")
	}
}

func TestStackWarning_OtherToolsNeverWarn(t *testing.T) {
	h := &Handler{pool: testutil.Pool(t)}
	stackID, orgID := pulumiStack(t, h, "opentofu")
	if got := getWarning(t, h, stackID, orgID); got != "" {
		t.Fatalf("non-pulumi stack must not warn, got %q", got)
	}
}

func TestStackWarning_RepeatedGetIsStableAndWritesNothing(t *testing.T) {
	h := &Handler{pool: testutil.Pool(t)}
	stackID, orgID := pulumiStack(t, h, "pulumi")
	updatedAt := func() time.Time {
		var u time.Time
		if err := h.pool.QueryRow(context.Background(), `SELECT updated_at FROM stacks WHERE id = $1`, stackID).Scan(&u); err != nil {
			t.Fatal(err)
		}
		return u
	}
	before := updatedAt()
	first := getWarning(t, h, stackID, orgID)
	second := getWarning(t, h, stackID, orgID)
	if first == "" || first != second {
		t.Fatalf("warning not stable: %q vs %q", first, second)
	}
	if !updatedAt().Equal(before) {
		t.Fatal("reading the stack must not change updated_at")
	}
}
