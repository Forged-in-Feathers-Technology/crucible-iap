// SPDX-License-Identifier: AGPL-3.0-or-later
package config

import (
	"net/url"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestDatabaseURL_Preference(t *testing.T) {
	raw := "postgres://external:synthetic-secret@first:5432,second:5433/cluster?sslmode=verify-full&target_session_attrs=read-write&pool_max_conns=7"
	t.Setenv("DATABASE_URL", raw)
	t.Setenv("POSTGRES_HOST", "legacy")
	t.Setenv("POSTGRES_PASSWORD", "legacy-secret")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.DatabaseURL(); got != raw {
		t.Fatal("DATABASE_URL was not preserved byte-for-byte")
	}
}

func TestDatabaseURL_Legacy(t *testing.T) {
	t.Setenv("DATABASE_URL", "")
	t.Setenv("POSTGRES_HOST", "localhost")
	t.Setenv("POSTGRES_PORT", "5432")
	t.Setenv("POSTGRES_DB", "crucible")
	t.Setenv("POSTGRES_USER", "operator@team")
	t.Setenv("POSTGRES_PASSWORD", "p@ss:/?#% word")
	t.Setenv("POSTGRES_SSLMODE", "verify-full")
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := pgxpool.ParseConfig(cfg.DatabaseURL())
	if err != nil {
		t.Fatal("legacy URL did not parse")
	}
	if parsed.ConnConfig.User != "operator@team" || parsed.ConnConfig.Password != "p@ss:/?#% word" {
		t.Fatal("legacy credentials did not round-trip")
	}
	u, err := url.Parse(cfg.DatabaseURL())
	if err != nil || u.Query().Get("sslmode") != "verify-full" {
		t.Fatal("SSL override was not preserved")
	}
	t.Setenv("POSTGRES_SSLMODE", "")
	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	u, err = url.Parse(cfg.DatabaseURL())
	if err != nil || u.Query().Get("sslmode") != "disable" {
		t.Fatal("default SSL mode changed")
	}
}
