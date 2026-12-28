// SPDX-License-Identifier: AGPL-3.0-or-later
package webhooks

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// X-Event-Key is chosen by the sender, so it must not select a path that skips
// authentication.
func TestBitbucketRequiresSignature(t *testing.T) {
	body := `{"push":{"changes":[{"new":{"type":"branch","name":"main","target":{"hash":"abc"}}}]}}`
	mac := hmac.New(sha256.New, []byte("synthetic-secret"))
	mac.Write([]byte(body))
	valid := "sha256=" + hex.EncodeToString(mac.Sum(nil))

	for name, tc := range map[string]struct {
		signature string
		accepted  bool
	}{
		"none":  {"", false},
		"wrong": {"sha256=00", false},
		"valid": {valid, true},
	} {
		r := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
		r.Header.Set("X-Event-Key", "repo:push")
		if tc.signature != "" {
			r.Header.Set("X-Hub-Signature", tc.signature)
		}
		event, err := parseAndVerify(r, []byte(body), "synthetic-secret")
		if got := err == nil && event != nil; got != tc.accepted {
			t.Errorf("%s signature: accepted=%v, want %v (err %v)", name, got, tc.accepted, err)
		}
	}
}
