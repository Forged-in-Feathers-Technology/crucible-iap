// SPDX-License-Identifier: AGPL-3.0-or-later
package githubapp

import (
	"context"
	"testing"

	"github.com/ponack/crucible-iap/internal/testutil"
	"github.com/ponack/crucible-iap/internal/vault"
)

// A stack with no GitHub App installation yields no token and no error, so the
// caller keeps using its PAT integration.
func TestCloneToken_NoInstallation(t *testing.T) {
	pool := testutil.Pool(t)
	orgID := testutil.InsertOrg(t, pool)
	stackID := testutil.InsertStack(t, pool, orgID)
	v := vault.NewWithSalt("test-secret", []byte("test-salt"))

	tok, err := CloneToken(context.Background(), pool, v, stackID)
	if err != nil || tok != "" {
		t.Fatalf("got (%q, %v), want (\"\", nil)", tok, err)
	}
}

func TestCloneToken_UnknownStack(t *testing.T) {
	pool := testutil.Pool(t)
	v := vault.NewWithSalt("test-secret", []byte("test-salt"))
	tok, err := CloneToken(context.Background(), pool, v, "00000000-0000-0000-0000-000000000000")
	if err != nil || tok != "" {
		t.Fatalf("got (%q, %v), want (\"\", nil)", tok, err)
	}
}
