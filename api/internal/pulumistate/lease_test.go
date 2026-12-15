// SPDX-License-Identifier: AGPL-3.0-or-later

package pulumistate

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/ponack/crucible-iap/internal/testutil"
)

const (
	realUpdate   = `{"options":{"dryRun":false}}`
	dryUpdate    = `{"options":{"dryRun":true}}`
	checkpointV3 = `{"version":3,"deployment":{"resources":[{"urn":"saved"}]}}`
)

func (f fixture) setStatus(t *testing.T, status string) {
	t.Helper()
	if _, err := f.pool.Exec(context.Background(), `UPDATE runs SET status=$2 WHERE id=$1`, f.job.RunID, status); err != nil {
		t.Fatal(err)
	}
}

func (f fixture) preview(t *testing.T) {
	t.Helper()
	f.setStatus(t, "planning")
	f.job.Phase = "preview"
	res := f.do(t, http.MethodGet, testPath+"/export", "")
	if res.Code != http.StatusOK {
		t.Fatalf("preview export: %d %s", res.Code, res.Body)
	}
	f.setStatus(t, "applying")
}

func (f fixture) withDifferentRun(t *testing.T) fixture {
	t.Helper()
	f.job.RunID = testutil.InsertRun(t, f.pool, f.job.StackID, "applying", "tracked")
	dispatched(t, f.pool, f.job.RunID)
	return f
}

func patch(f fixture, path, token, body string) *httptest.ResponseRecorder {
	return send(f.e, http.MethodPatch, path+"/checkpoint", token, "", strings.NewReader(body))
}

func assertOK(t *testing.T, res *httptest.ResponseRecorder) {
	t.Helper()
	if res.Code != http.StatusOK {
		t.Fatalf("expected success: %d %s", res.Code, res.Body)
	}
}

func TestLease_SecondMutatingUpdateRefused(t *testing.T) {
	first := newFixture(t, true)
	second := first.withDifferentRun(t)
	first.preview(t)
	second.preview(t)
	staged := second.createUpdate(t)
	_, _ = first.lease(t)
	assertPulumiError(t, second.do(t, http.MethodPost, testPath+"/update", realUpdate), http.StatusConflict)
	assertPulumiError(t, second.do(t, http.MethodPost, staged, ""), http.StatusConflict)
}

func TestLease_SupersededWriterRejected(t *testing.T) {
	first := newFixture(t, true)
	oldPath, oldToken := first.lease(t)
	if _, err := first.pool.Exec(context.Background(), `
		UPDATE pulumi_updates SET lease_expires_at = now() - interval '1 second'
		WHERE run_id = $1
	`, first.job.RunID); err != nil {
		t.Fatal(err)
	}
	second := first.withDifferentRun(t)
	path, token := second.lease(t)
	res := patch(first, oldPath, oldToken, checkpointV3)
	assertPulumiError(t, res, http.StatusConflict)
	if !strings.Contains(res.Body.String(), errStaleLease.msg) {
		t.Fatalf("unexpected rejection %s", res.Body)
	}
	before, err := (Store{first.pool}).Get(context.Background(), first.job.StackID)
	if err != nil || before.Revision != 0 {
		t.Fatalf("stale writer modified revision: %+v %v", before, err)
	}
	assertOK(t, patch(second, path, token, checkpointV3))
	var epoch int64
	err = first.pool.QueryRow(context.Background(), `SELECT lease_epoch FROM pulumi_states WHERE stack_id = $1`, first.job.StackID).Scan(&epoch)
	if err != nil || epoch != 2 {
		t.Fatalf("expected second lease epoch, got %d %v", epoch, err)
	}
}

func TestLease_CanceledRunKeepsLease(t *testing.T) {
	f := newFixture(t, true)
	path, token := f.lease(t)
	f.setStatus(t, "canceled")
	assertOK(t, patch(f, path, token, checkpointV3))
	assertPulumiError(t, f.do(t, http.MethodPost, testPath+"/update", realUpdate), http.StatusConflict)
}

func TestLease_RenewCappedAtTokenExpiry(t *testing.T) {
	f := newFixture(t, true)
	f.job.ExpiresAt = jwt.NewNumericDate(time.Now().Add(time.Minute))
	path, token := f.lease(t)
	res := send(f.e, http.MethodPost, path+"/renew_lease", token, "", strings.NewReader(`{"duration":300}`))
	if got := jsonField(t, res, "token"); "update-token "+got != token {
		t.Fatal("renewal changed the update token")
	}
	var expires, tokenExpires time.Time
	err := f.pool.QueryRow(context.Background(), `
		SELECT lease_expires_at, token_expires_at FROM pulumi_updates WHERE run_id = $1
	`, f.job.RunID).Scan(&expires, &tokenExpires)
	if err != nil || !expires.Equal(tokenExpires) || !tokenExpires.Equal(f.job.ExpiresAt.Time) {
		t.Fatalf("renewal did not respect expiration: %s %s %v", expires, tokenExpires, err)
	}
}

func TestPendingOps_BlockMutationNotPreview(t *testing.T) {
	f := newFixture(t, true)
	path, token := f.lease(t)
	assertOK(t, patch(f, path, token, `{"version":3,"deployment":{"pending_operations":[{"type":"creating"}]}}`))
	assertOK(t, send(f.e, http.MethodPost, path+"/complete", token, "", strings.NewReader(`{"status":"failed"}`)))
	second := f.withDifferentRun(t)
	second.preview(t)
	res := second.do(t, http.MethodPost, testPath+"/destroy", realUpdate)
	assertPulumiError(t, res, http.StatusConflict)
	if !strings.Contains(res.Body.String(), errPendingOps.msg) {
		t.Fatalf("unexpected rejection %s", res.Body)
	}
	assertOK(t, second.do(t, http.MethodPost, testPath+"/destroy", dryUpdate))
}

func TestDryRunCannotWrite(t *testing.T) {
	f := newFixture(t, true)
	f.setStatus(t, "planning")
	f.job.Phase = "preview"
	updateID := jsonField(t, f.do(t, http.MethodPost, testPath+"/preview", dryUpdate), "updateID")
	path := testPath + "/update/" + updateID
	token := "update-token " + jsonField(t, f.do(t, http.MethodPost, path, ""), "token")
	res := patch(f, path, token, checkpointV3)
	assertPulumiError(t, res, http.StatusConflict)
	if !strings.Contains(res.Body.String(), errPreviewWrite.msg) {
		t.Fatalf("unexpected rejection %s", res.Body)
	}
}

func TestLease_RevisionRecheckedAtStartAndOnPreviewReads(t *testing.T) {
	f := newFixture(t, true)
	f.preview(t)
	staged := f.createUpdate(t)
	second := f.withDifferentRun(t)
	path, token := second.lease(t)
	assertOK(t, patch(second, path, token, checkpointV3))
	assertOK(t, send(f.e, http.MethodPost, path+"/complete", token, "", strings.NewReader(`{"status":"succeeded"}`)))
	for name, res := range map[string]*httptest.ResponseRecorder{
		"start":        f.do(t, http.MethodPost, staged, ""),
		"new mutation": f.do(t, http.MethodPost, testPath+"/update", realUpdate),
	} {
		assertPulumiError(t, res, http.StatusConflict)
		if !strings.Contains(res.Body.String(), errStalePreview.msg) {
			t.Fatalf("%s: unexpected rejection %s", name, res.Body)
		}
	}
	f.setStatus(t, "planning")
	f.job.Phase = "preview"
	res := f.do(t, http.MethodGet, testPath+"/export", "")
	assertPulumiError(t, res, http.StatusConflict)
	if !strings.Contains(res.Body.String(), errStalePreview.msg) {
		t.Fatalf("later preview export changed binding: %s", res.Body)
	}
}

func TestLease_TerminalRunCannotStartOrCreate(t *testing.T) {
	f := newFixture(t, true)
	f.preview(t)
	staged := f.createUpdate(t)
	f.setStatus(t, "finished")
	assertPulumiError(t, f.do(t, http.MethodPost, staged, ""), http.StatusConflict)
	assertPulumiError(t, f.do(t, http.MethodPost, testPath+"/update", realUpdate), http.StatusConflict)
	f.job.Phase = "preview"
	assertPulumiError(t, f.do(t, http.MethodGet, testPath+"/export", ""), http.StatusConflict)
}

func TestLease_RenewSerializesWithEpochChange(t *testing.T) {
	f := newFixture(t, true)
	path, token := f.lease(t)
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback(context.Background())
	if err := lockStack(ctx, tx, f.job.StackID); err != nil {
		t.Fatal(err)
	}

	store := Store{f.pool}
	update, err := store.UpdateByToken(ctx, strings.TrimPrefix(token, "update-token "))
	if err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() { result <- store.Renew(ctx, update, leaseDuration) }()
	for {
		var waiting bool
		err := f.pool.QueryRow(ctx, `
			SELECT EXISTS (SELECT 1 FROM pg_stat_activity
			WHERE wait_event_type='Lock' AND query LIKE '%FROM stacks WHERE id = $1 FOR UPDATE%')
		`).Scan(&waiting)
		if err != nil {
			t.Fatalf("observe pending renewal %s: %v", path, err)
		}
		if waiting {
			break
		}
		select {
		case err := <-result:
			t.Fatalf("renewal bypassed the stack lock: %v", err)
		case <-time.After(10 * time.Millisecond):
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE pulumi_states SET lease_epoch=lease_epoch+1 WHERE stack_id=$1`, f.job.StackID); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-result; err != errStaleLease {
		t.Fatalf("wanted stale lease rejection, got %v", err)
	}
}
