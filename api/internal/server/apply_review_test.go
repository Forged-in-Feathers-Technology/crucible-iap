// SPDX-License-Identifier: AGPL-3.0-or-later
package server

import (
	"net/http"
	"strings"
	"testing"

	"github.com/golang-jwt/jwt/v5"
	"github.com/ponack/crucible-iap/internal/testutil"
)

func runnerToken(t *testing.T, run, stack, phase string) string {
	t.Helper()
	raw, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"run_id": run, "stack_id": stack, "aud": []string{"runner"}, "phase": phase,
	}).SignedString([]byte(scopeSecret))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestPlannedCommit_RecordedOnce(t *testing.T) {
	f := newPRFix(t)
	run := testutil.InsertRun(t, f.pool, f.stack, "preparing", "tracked")
	path := "/internal/runs/" + run + "/commit"
	preview := runnerToken(t, run, f.stack, "preview")
	recorded := func() string {
		return f.str(t, `SELECT COALESCE(planned_commit,'') FROM runs WHERE id = $1`, run)
	}

	if code := scopeRequest(f.s, http.MethodPost, path, preview, `{"sha":"main"}`); code != http.StatusBadRequest {
		t.Fatalf("not a commit id: %d, want 400", code)
	}
	if code := scopeRequest(f.s, http.MethodPost, path, runnerToken(t, run, f.stack, "apply"), `{"sha":"`+shaTwo+`"}`); code != http.StatusNoContent || recorded() != "" {
		t.Fatalf("apply phase: %d, recorded %q", code, recorded())
	}
	if code := scopeRequest(f.s, http.MethodPost, path, preview, `{"sha":"`+shaOne+`"}`); code != http.StatusNoContent {
		t.Fatalf("record: %d", code)
	}
	// Code from the repository runs later with the same token; it cannot move the pin.
	scopeRequest(f.s, http.MethodPost, path, preview, `{"sha":"`+shaTwo+`"}`)
	if got := recorded(); got != shaOne {
		t.Fatalf("planned commit = %q, want the first one", got)
	}
}

func TestPlanArtifacts_OnlyDuringThePlan(t *testing.T) {
	f := newPRFix(t)
	for name, tc := range map[string]struct{ status, phase string }{
		"after the plan": {"unconfirmed", "preview"},
		"during apply":   {"applying", "apply"},
		"apply token":    {"planning", "apply"},
	} {
		run := testutil.InsertRun(t, f.pool, f.stack, tc.status, "tracked")
		token := runnerToken(t, run, f.stack, tc.phase)
		for _, path := range []string{"plan", "plan-json", "plan-summary", "cost"} {
			code := scopeRequest(f.s, http.MethodPost, "/internal/runs/"+run+"/"+path, token, strings.Repeat("{}", 1))
			if code != http.StatusConflict {
				t.Errorf("%s: %s = %d, want 409", name, path, code)
			}
		}
	}
}
