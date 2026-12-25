// SPDX-License-Identifier: AGPL-3.0-or-later
package migrations_test

import (
	"context"
	"testing"
)

func TestMigration089(t *testing.T) {
	ctx := context.Background()
	tx := pulumiMigrationTx(t, ctx)
	if _, err := tx.Exec(ctx, `CREATE TYPE policy_type AS ENUM ('post_plan','approval')`); err != nil {
		t.Fatal(err)
	}
	up := readMigration(t, "089_validation_policy_type.up.sql")
	applyMigration(t, tx, up)
	applyMigration(t, tx, up)
	var count int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM pg_enum WHERE enumtypid='policy_type'::regtype AND enumlabel='validation'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("validation enum count=%d", count)
	}
	applyMigration(t, tx, readMigration(t, "089_validation_policy_type.down.sql"))
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM pg_enum WHERE enumtypid='policy_type'::regtype AND enumlabel='validation'`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatal("down unexpectedly removed existing enum value")
	}
}
