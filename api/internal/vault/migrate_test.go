// SPDX-License-Identifier: AGPL-3.0-or-later
package vault

import (
	"bytes"
	"context"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/ponack/crucible-iap/internal/db"
)

const testSecret = "synthetic-secret-key-32-characters!"

// vaultDB creates a throwaway database so faults never touch the shared schema.
func vaultDB(t *testing.T, migrate bool) *pgxpool.Pool {
	t.Helper()
	raw := os.Getenv("TEST_DATABASE_URL")
	if raw == "" {
		t.Fatal("TEST_DATABASE_URL required; role must be allowed CREATE DATABASE")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	adminCfg, err := pgxpool.ParseConfig(raw)
	if err != nil {
		t.Fatal("TEST_DATABASE_URL did not parse")
	}
	admin, err := pgx.ConnectConfig(ctx, adminCfg.ConnConfig)
	if err != nil {
		t.Fatal(err)
	}
	name := "p07v_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{name}.Sanitize()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec(context.Background(), "DROP DATABASE "+pgx.Identifier{name}.Sanitize()+" WITH (FORCE)"); err != nil {
			t.Errorf("drop isolated database: %v", err)
		}
		_ = admin.Close(context.Background())
	})
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal("TEST_DATABASE_URL must be a postgres URL")
	}
	u.Path = "/" + name
	if migrate {
		if err := db.Migrate(u.String(), false); err != nil {
			t.Fatal(err)
		}
	}
	pool, err := pgxpool.New(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func mustExec(t *testing.T, pool *pgxpool.Pool, sql string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), sql); err != nil {
		t.Fatal(err)
	}
}

func failVaultInsert(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	mustExec(t, pool, `CREATE FUNCTION fail_vault() RETURNS trigger LANGUAGE plpgsql AS
		$$ BEGIN RAISE EXCEPTION 'injected' USING ERRCODE = '42501'; END $$`)
	mustExec(t, pool, `CREATE TRIGGER fail_vault BEFORE INSERT ON vault_config
		FOR EACH ROW EXECUTE FUNCTION fail_vault()`)
}

func storedSalt(t *testing.T, pool *pgxpool.Pool) []byte {
	t.Helper()
	var salt []byte
	if err := pool.QueryRow(context.Background(), `SELECT salt FROM vault_config`).Scan(&salt); err != nil {
		t.Fatal(err)
	}
	return salt
}

func TestLoadOrCreate_UndefinedTable(t *testing.T) {
	v, err := LoadOrCreate(context.Background(), vaultDB(t, false), testSecret)
	if err != nil || v == nil {
		t.Fatalf("pre-migration fallback: %v", err)
	}
	enc, err := v.EncryptFor("ctx", []byte("legacy"))
	if err != nil {
		t.Fatal(err)
	}
	if plain, err := New(testSecret).DecryptFor("ctx", enc); err != nil || string(plain) != "legacy" {
		t.Fatalf("fallback is not the legacy vault: %v", err)
	}
}

func TestLoadOrCreate_InsertFailureFails(t *testing.T) {
	pool := vaultDB(t, true)
	failVaultInsert(t, pool)
	v, err := LoadOrCreate(context.Background(), pool, testSecret)
	if v != nil || err == nil {
		t.Fatalf("insert failure must stop startup: vault=%v err=%v", v != nil, err)
	}
}

func TestLoadOrCreate_SecretsSurviveFailure(t *testing.T) {
	pool := vaultDB(t, true)
	first, err := LoadOrCreate(context.Background(), pool, testSecret)
	if err != nil {
		t.Fatal(err)
	}
	enc, err := first.EncryptFor("ctx", []byte("keep me"))
	if err != nil {
		t.Fatal(err)
	}
	salt := storedSalt(t, pool)
	failVaultInsert(t, pool)
	if v, err := LoadOrCreate(context.Background(), pool, testSecret); v != nil || err == nil {
		t.Fatal("boot succeeded despite insert failure")
	}
	if !bytes.Equal(salt, storedSalt(t, pool)) {
		t.Fatal("salt changed")
	}
	mustExec(t, pool, `DROP TRIGGER fail_vault ON vault_config`)
	again, err := LoadOrCreate(context.Background(), pool, testSecret)
	if err != nil {
		t.Fatal(err)
	}
	if plain, err := again.DecryptFor("ctx", enc); err != nil || string(plain) != "keep me" {
		t.Fatalf("earlier secret unreadable: %v", err)
	}
}

func TestLoadOrCreate_BeginAndCommitFailure(t *testing.T) {
	pool := vaultDB(t, true)
	mustExec(t, pool, `CREATE FUNCTION fail_commit() RETURNS trigger LANGUAGE plpgsql AS
		$$ BEGIN RAISE EXCEPTION 'injected'; END $$`)
	mustExec(t, pool, `CREATE CONSTRAINT TRIGGER fail_commit AFTER UPDATE ON vault_config
		DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION fail_commit()`)
	if v, err := LoadOrCreate(context.Background(), pool, testSecret); v != nil || err == nil {
		t.Fatal("commit failure was swallowed")
	}
	var rows int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM vault_config`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("partial vault config: rows=%d err=%v", rows, err)
	}
	pool.Close()
	if v, err := LoadOrCreate(context.Background(), pool, testSecret); v != nil || err == nil {
		t.Fatal("begin failure was swallowed")
	}
}
