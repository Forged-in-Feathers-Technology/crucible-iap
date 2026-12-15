// SPDX-License-Identifier: AGPL-3.0-or-later

package migrations_test

import (
	"context"
	"testing"

	"github.com/google/uuid"
)

func TestMigration087(t *testing.T) {
	ctx := context.Background()
	tx := pulumiMigrationTx(t, ctx)
	applyMigration(t, tx, readMigration(t, "086_pulumi_state.up.sql"))
	up := readMigration(t, "087_pulumi_adoption_evidence.up.sql")
	down := readMigration(t, "087_pulumi_adoption_evidence.down.sql")
	applyMigration(t, tx, up)
	applyMigration(t, tx, up)

	var stack string
	if err := tx.QueryRow(ctx, `INSERT INTO stacks (slug) VALUES ('s') RETURNING id`).Scan(&stack); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO pulumi_adoption_requests (stack_id, org_id, project, name, legacy_key, reason, outcome)
		VALUES ($1, $2, 'p', 'n', NULL, 'r', 'missing_history')
	`, stack, uuid.NewString()); err != nil {
		t.Fatal(err)
	}

	applyMigration(t, tx, down)
	var columns, rows int
	var nullable string
	if err := tx.QueryRow(ctx, `
		SELECT count(*) FROM information_schema.columns WHERE table_schema = current_schema()
		  AND (column_name LIKE 'expected_%' OR column_name IN
		       ('outcome', 'candidate_evidence', 'resolved_candidate', 'pulumi_blocked_at'))
	`).Scan(&columns); err != nil || columns != 0 {
		t.Fatalf("rollback left columns: %d %v", columns, err)
	}
	if err := tx.QueryRow(ctx, `
		SELECT is_nullable FROM information_schema.columns
		WHERE table_schema = current_schema() AND column_name = 'legacy_key'
	`).Scan(&nullable); err != nil || nullable != "NO" {
		t.Fatalf("legacy_key nullable=%q %v", nullable, err)
	}
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM pulumi_adoption_requests`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("keyless rows: %d %v", rows, err)
	}
}
