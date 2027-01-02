// SPDX-License-Identifier: AGPL-3.0-or-later
package server

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/ponack/crucible-iap/internal/testutil"
)

// oldActionLink builds a link as sent by releases up to v0.10.8, correctly signed.
func oldActionLink(run, action string) string {
	expiry := time.Now().Add(time.Hour).Unix()
	mac := hmac.New(sha256.New, []byte(scopeSecret))
	fmt.Fprintf(mac, "%s:%s:%d", run, action, expiry)
	return fmt.Sprintf("/api/v1/runs/%s/chatops/%s?token=%d.%s", run, action, expiry, hex.EncodeToString(mac.Sum(nil)))
}

// A link from a notification must not change a run: it carries no identity, and
// anything that reads the message can fetch it.
func TestActionLink_ChangesNothingAndOpensTheRun(t *testing.T) {
	f := newPRFix(t)
	for action, status := range map[string]string{
		"confirm": "unconfirmed",
		"approve": "pending_approval",
		"discard": "unconfirmed",
	} {
		run := testutil.InsertRun(t, f.pool, f.stack, status, "tracked")
		rec := httptest.NewRecorder()
		f.s.echo.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, oldActionLink(run, action), nil))

		if got := f.str(t, `SELECT status FROM runs WHERE id = $1`, run); got != status {
			t.Errorf("%s: run is %q, want %q", action, got, status)
		}
		if loc := rec.Header().Get("Location"); rec.Code != http.StatusFound || loc != "http://localhost/runs/"+run {
			t.Errorf("%s: %d to %q, want a redirect to the run page", action, rec.Code, loc)
		}
	}
}

func TestActionLink_BadRunID(t *testing.T) {
	f := newPRFix(t)
	rec := httptest.NewRecorder()
	f.s.echo.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/v1/runs/not-a-run/chatops/confirm", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("%d, want 404", rec.Code)
	}
}
