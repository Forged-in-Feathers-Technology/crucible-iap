// SPDX-License-Identifier: AGPL-3.0-or-later
package main

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func recordingBoot(calls *[]string, connectErr, migrateErr error) bootDB {
	return bootDB{
		connect: func(context.Context, string) (*pgxpool.Pool, error) {
			*calls = append(*calls, "connect")
			return nil, connectErr
		},
		migrate: func(string, bool) error {
			*calls = append(*calls, "migrate")
			return migrateErr
		},
	}
}

func TestStartup_APIWaitsBeforeMigrate(t *testing.T) {
	var calls []string
	if _, err := recordingBoot(&calls, nil, nil).api(context.Background(), "dsn"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(calls, []string{"connect", "migrate"}) {
		t.Fatalf("calls=%v", calls)
	}

	calls = nil
	down := errors.New("down")
	if _, err := recordingBoot(&calls, down, nil).api(context.Background(), "dsn"); !errors.Is(err, down) {
		t.Fatalf("err=%v", err)
	}
	if !slices.Equal(calls, []string{"connect"}) {
		t.Fatalf("migrated without a database: %v", calls)
	}
}

func TestStartup_APIMigrationErrorIsFatal(t *testing.T) {
	var calls []string
	bad := errors.New("bad migration")
	b := recordingBoot(&calls, nil, bad)
	b.connect = func(context.Context, string) (*pgxpool.Pool, error) {
		// A lazy pool that never dials, so Close on the error path is real.
		return pgxpool.New(context.Background(), "postgres://u@127.0.0.1:1/db?sslmode=disable")
	}
	pool, err := b.api(context.Background(), "dsn")
	if pool != nil || !errors.Is(err, bad) {
		t.Fatalf("pool=%v err=%v", pool != nil, err)
	}
}

func TestStartup_WorkerWaits(t *testing.T) {
	var calls []string
	if _, err := recordingBoot(&calls, nil, nil).worker(context.Background(), "dsn"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(calls, []string{"connect"}) {
		t.Fatalf("calls=%v", calls)
	}
}
