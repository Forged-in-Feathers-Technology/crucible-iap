// SPDX-License-Identifier: AGPL-3.0-or-later

package migrations_test

import (
	"context"
	"io/fs"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/ponack/crucible-iap/internal/testutil"
	"github.com/ponack/crucible-iap/migrations"
)

const (
	oldRunnerImage = "ghcr.io/ponack/crucible-iap-runner:latest"
	orgRunnerImage = "ghcr.io/forged-in-feathers-technology/crucible-iap-runner:latest"
)

// TestMigration085 runs the up and down files against the real system_settings
// row. Every case runs in a transaction that is rolled back, so the database is
// left as it was found.
func TestMigration085(t *testing.T) {
	pool := testutil.Pool(t)
	up := readMigration(t, "085_runner_default_image_org.up.sql")
	down := readMigration(t, "085_runner_default_image_org.down.sql")

	cases := []struct {
		name      string
		stored    string
		afterUp   string
		afterDown string
	}{
		{"old default moves and returns", oldRunnerImage, orgRunnerImage, oldRunnerImage},
		{"custom image is kept",
			"registry.example.com/team/runner:1.2",
			"registry.example.com/team/runner:1.2",
			"registry.example.com/team/runner:1.2"},
		{"pinned old-path tag is kept",
			"ghcr.io/ponack/crucible-iap-runner:0.9.11",
			"ghcr.io/ponack/crucible-iap-runner:0.9.11",
			"ghcr.io/ponack/crucible-iap-runner:0.9.11"},
		{"pinned org-path tag is kept",
			"ghcr.io/forged-in-feathers-technology/crucible-iap-runner:0.9.11",
			"ghcr.io/forged-in-feathers-technology/crucible-iap-runner:0.9.11",
			"ghcr.io/forged-in-feathers-technology/crucible-iap-runner:0.9.11"},
		// Down cannot tell a migrated value from one the operator typed: the
		// exact org default goes back to the old default.
		{"org default stays on up and reverses on down", orgRunnerImage, orgRunnerImage, oldRunnerImage},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatalf("begin: %v", err)
			}
			defer func() { _ = tx.Rollback(ctx) }()

			tag, err := tx.Exec(ctx, `UPDATE system_settings SET runner_default_image = $1`, tc.stored)
			if err != nil || tag.RowsAffected() != 1 {
				t.Fatalf("seed: rows=%d err=%v", tag.RowsAffected(), err)
			}

			applyMigration(t, tx, up)
			assertStoredImage(t, tx, "up", tc.afterUp)
			assertColumnDefault(t, tx, "up", orgRunnerImage)

			applyMigration(t, tx, down)
			assertStoredImage(t, tx, "down", tc.afterDown)
			assertColumnDefault(t, tx, "down", oldRunnerImage)
		})
	}
}

func readMigration(t *testing.T, name string) string {
	t.Helper()
	b, err := fs.ReadFile(migrations.FS, name)
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return string(b)
}

func applyMigration(t *testing.T, tx pgx.Tx, sql string) {
	t.Helper()
	if _, err := tx.Exec(context.Background(), sql); err != nil {
		t.Fatalf("apply migration: %v", err)
	}
}

func assertStoredImage(t *testing.T, tx pgx.Tx, step, want string) {
	t.Helper()
	var got string
	err := tx.QueryRow(context.Background(),
		`SELECT runner_default_image FROM system_settings WHERE id = true`).Scan(&got)
	if err != nil {
		t.Fatalf("read stored image after %s: %v", step, err)
	}
	if got != want {
		t.Errorf("stored image after %s = %q, want %q", step, got, want)
	}
}

func assertColumnDefault(t *testing.T, tx pgx.Tx, step, want string) {
	t.Helper()
	var got string
	err := tx.QueryRow(context.Background(), `
		SELECT column_default FROM information_schema.columns
		WHERE table_schema = current_schema()
		  AND table_name = 'system_settings'
		  AND column_name = 'runner_default_image'
	`).Scan(&got)
	if err != nil {
		t.Fatalf("read column default after %s: %v", step, err)
	}
	if !strings.Contains(got, "'"+want+"'") {
		t.Errorf("column default after %s = %q, want %q", step, got, want)
	}
}
