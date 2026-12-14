// SPDX-License-Identifier: AGPL-3.0-or-later

package migrations_test

import (
	"context"
	"testing"

	"github.com/ponack/crucible-iap/internal/testutil"
)

func TestMigration086(t *testing.T) {
	pool := testutil.Pool(t)
	ctx := context.Background()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(ctx)
	up := readMigration(t, "086_pulumi_state.up.sql")
	down := readMigration(t, "086_pulumi_state.down.sql")
	applyMigration(t, tx, down)
	applyMigration(t, tx, up)
	applyMigration(t, tx, up)
	var org, stack string
	if err := tx.QueryRow(ctx, `INSERT INTO organizations (slug,name) VALUES (gen_random_uuid()::text, 'migration test') RETURNING id`).Scan(&org); err != nil {
		t.Fatal(err)
	}
	if err := tx.QueryRow(ctx, `
		INSERT INTO stacks (org_id, slug, name, tool, repo_url) VALUES ($1, gen_random_uuid()::text, 'test', 'pulumi', 'https://example.test')
		RETURNING id
	`, org).Scan(&stack); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO pulumi_states (stack_id, former_stack_id, org_id, project, name) VALUES ($1, $1, $2, 'proj', 'stack')`, stack, org); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM stacks WHERE id=$1`, stack); err != nil {
		t.Fatal(err)
	}
	var retired bool
	if err := tx.QueryRow(ctx, `SELECT stack_id IS NULL FROM pulumi_states WHERE former_stack_id=$1`, stack).Scan(&retired); err != nil || !retired {
		t.Fatalf("checkpoint was not retained: %t %v", retired, err)
	}
	applyMigration(t, tx, down)
	var tables, columns int
	if err := tx.QueryRow(ctx, `
		SELECT count(*) FROM information_schema.tables
		WHERE table_schema = current_schema() AND table_name IN ('pulumi_states','pulumi_updates','pulumi_adoption_requests')
	`).Scan(&tables); err != nil || tables != 0 {
		t.Fatalf("rollback left tables: %d %v", tables, err)
	}
	if err := tx.QueryRow(ctx, `
		SELECT count(*) FROM information_schema.columns
		WHERE table_schema = current_schema() AND table_name IN ('stacks','runs') AND column_name LIKE 'pulumi_%'
	`).Scan(&columns); err != nil || columns != 0 {
		t.Fatalf("rollback left columns: %d %v", columns, err)
	}
}
