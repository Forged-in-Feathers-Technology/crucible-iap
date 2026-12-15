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
	"github.com/ponack/crucible-iap/internal/vault"
)

func TestPulumiBackendWarning(t *testing.T) {
	for name, tc := range map[string]struct {
		tool     string
		external bool
		history  backendHistory
		want     string
	}{
		"other tool":          {"opentofu", true, backendHistory{mode: "managed"}, ""},
		"new stack default":   {"pulumi", false, backendHistory{}, ""},
		"new stack external":  {"pulumi", true, backendHistory{}, ""},
		"managed to external": {"pulumi", true, backendHistory{mode: "managed"}, "points away"},
		"unbound with state":  {"pulumi", true, backendHistory{managedState: true}, "points away"},
		"external stays":      {"pulumi", true, backendHistory{mode: "external"}, ""},
		"external to managed": {"pulumi", false, backendHistory{mode: "external"}, "external secret store"},
		"managed stays":       {"pulumi", false, backendHistory{mode: "managed", managedState: true}, ""},
	} {
		got := pulumiBackendWarning(tc.tool, tc.external, tc.history, nil)
		if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: got %q", name, got)
		}
		if got != "" && !strings.Contains(got, PulumiBackendDocURL) {
			t.Errorf("%s: no guide link", name)
		}
	}
}

func TestPulumiBackendWarning_LookupErrorDegrades(t *testing.T) {
	got := pulumiBackendWarning("pulumi", true, backendHistory{}, errors.New("secret detail"))
	if !strings.HasPrefix(got, "Crucible could not check") {
		t.Fatalf("want could-not-check text, got %q", got)
	}
	if strings.Contains(got, "secret detail") || !strings.Contains(got, PulumiBackendDocURL) {
		t.Fatalf("must not leak the error and must link the doc: %q", got)
	}
}

func warningHandler(t *testing.T) *Handler {
	t.Helper()
	pool := testutil.Pool(t)
	v, err := vault.LoadOrCreate(context.Background(), pool, "0123456789abcdef0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	return &Handler{pool: pool, vault: v}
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

func addStackEnv(t *testing.T, h *Handler, stackID, orgID, name, value string) {
	t.Helper()
	enc, err := h.vault.Encrypt(stackID, []byte(value))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.pool.Exec(context.Background(), `
		INSERT INTO stack_env_vars (stack_id, org_id, name, value_enc) VALUES ($1, $2, $3, $4)
	`, stackID, orgID, name, enc); err != nil {
		t.Fatal(err)
	}
}

func addSetVar(t *testing.T, h *Handler, stackID, orgID, name, value string) {
	t.Helper()
	ctx := context.Background()
	var setID string
	if err := h.pool.QueryRow(ctx, `
		INSERT INTO variable_sets (org_id, name) VALUES ($1, 'set-' || gen_random_uuid()::text) RETURNING id
	`, orgID).Scan(&setID); err != nil {
		t.Fatal(err)
	}
	enc, err := h.vault.EncryptFor("crucible-varset:"+setID, []byte(value))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.pool.Exec(ctx, `
		INSERT INTO variable_set_vars (variable_set_id, org_id, name, value_enc) VALUES ($1, $2, $3, $4)
	`, setID, orgID, name, enc); err != nil {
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

func markBackend(t *testing.T, h *Handler, stackID, mode string) {
	t.Helper()
	if _, err := h.pool.Exec(context.Background(), `UPDATE stacks SET pulumi_backend_mode = $2 WHERE id = $1`, stackID, mode); err != nil {
		t.Fatal(err)
	}
}

// The stack's own value outranks a variable set's, and blank means managed.
func TestStackWarning_EffectiveValue(t *testing.T) {
	const url = "s3://bucket"
	for name, tc := range map[string]struct {
		set, own, variable string
		warns              bool
	}{
		"nothing":           {warns: false},
		"stack value":       {own: url, warns: true},
		"set value":         {set: url, warns: true},
		"blank beats set":   {set: url, own: "  ", warns: false},
		"stack beats blank": {set: " ", own: url, warns: true},
		"lowercase ignored": {own: url, variable: "pulumi_backend_url", warns: false},
	} {
		t.Run(name, func(t *testing.T) {
			h := warningHandler(t)
			stackID, orgID := pulumiStack(t, h, "pulumi")
			markBackend(t, h, stackID, "managed")
			key := tc.variable
			if key == "" {
				key = "PULUMI_BACKEND_URL"
			}
			if tc.set != "" {
				addSetVar(t, h, stackID, orgID, key, tc.set)
			}
			if tc.own != "" {
				addStackEnv(t, h, stackID, orgID, key, tc.own)
			}
			got := getWarning(t, h, stackID, orgID)
			if (got != "") != tc.warns {
				t.Fatalf("warning = %q", got)
			}
			if strings.Contains(got, url) {
				t.Fatal("warning shows the backend URL")
			}
		})
	}
}

func TestStackWarning_OtherToolsNeverWarn(t *testing.T) {
	h := warningHandler(t)
	stackID, orgID := pulumiStack(t, h, "opentofu")
	if got := getWarning(t, h, stackID, orgID); got != "" {
		t.Fatalf("non-pulumi stack must not warn, got %q", got)
	}
}

func TestStackWarning_RepeatedGetIsStableAndWritesNothing(t *testing.T) {
	h := warningHandler(t)
	stackID, orgID := pulumiStack(t, h, "pulumi")
	markBackend(t, h, stackID, "external")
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
