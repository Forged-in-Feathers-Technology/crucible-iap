// SPDX-License-Identifier: AGPL-3.0-or-later

package migrations_test

import (
	"context"
	"testing"
)

func TestMigration088(t *testing.T) {
	ctx := context.Background()
	tx := pulumiMigrationTx(t, ctx)
	applyMigration(t, tx, readMigration(t, "086_pulumi_state.up.sql"))
	applyMigration(t, tx, readMigration(t, "087_pulumi_adoption_evidence.up.sql"))
	up := readMigration(t, "088_pulumi_dispatch.up.sql")
	down := readMigration(t, "088_pulumi_dispatch.down.sql")
	count := func() (n int) {
		t.Helper()
		if err := tx.QueryRow(ctx, `
			SELECT count(*) FROM information_schema.columns WHERE table_schema = current_schema()
			  AND (table_name = 'pulumi_backend_switch_requests' OR column_name LIKE 'pulumi_dispatch_%'
			       OR column_name LIKE 'pulumi_approved_%' OR column_name = 'pulumi_backend_epoch')
		`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	applyMigration(t, tx, up)
	applyMigration(t, tx, up)
	if count() == 0 {
		t.Fatal("up added nothing")
	}
	applyMigration(t, tx, down)
	if n := count(); n != 0 {
		t.Fatalf("rollback left %d", n)
	}
}
