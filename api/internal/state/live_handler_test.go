// SPDX-License-Identifier: AGPL-3.0-or-later
package state

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/labstack/echo/v4"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/ponack/crucible-iap/internal/testutil"
	"github.com/ponack/crucible-iap/internal/vault"
)

func addStackEnv(t *testing.T, pool *pgxpool.Pool, v *vault.Vault, orgID, stackID, name, value string) {
	t.Helper()
	enc, err := v.Encrypt(stackID, []byte(value))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO stack_env_vars (stack_id, org_id, name, value_enc) VALUES ($1, $2, $3, $4)
	`, stackID, orgID, name, enc); err != nil {
		t.Fatalf("addStackEnv: %v", err)
	}
}

type liveCall struct {
	creds              awsCreds
	region, typ, ident string
}

func TestGetLiveResource(t *testing.T) {
	pool := testutil.Pool(t)
	v := vault.NewWithSalt("test-secret", []byte("test-salt"))
	orgID := testutil.InsertOrg(t, pool)
	stackID := testutil.InsertStack(t, pool, orgID)

	var calls []liveCall
	var fetchErr error
	h := &Handler{
		pool:   pool,
		vault:  v,
		reader: fakeReader{data: []byte(identityState)},
		liveFetch: func(_ context.Context, c awsCreds, region, typ, id string) (json.RawMessage, error) {
			calls = append(calls, liveCall{c, region, typ, id})
			if fetchErr != nil {
				return nil, fetchErr
			}
			return json.RawMessage(`{"BucketName":"my-logs"}`), nil
		},
	}

	admin := testutil.InsertUser(t, pool)
	member := testutil.InsertUser(t, pool)
	viewer := testutil.InsertUser(t, pool)
	addOrgMember(t, pool, orgID, admin, "admin")
	addOrgMember(t, pool, orgID, member, "member")
	addOrgMember(t, pool, orgID, viewer, "member")

	run := func(userID, address string) (int, string, error) {
		rec, err := callAsAddress(t, h.GetLiveResource, stackID, orgID, userID, address)
		return rec.Code, rec.Body.String(), err
	}
	t.Run("no AWS credentials on the stack is 422", func(t *testing.T) {
		_, _, err := run(admin, "aws_s3_bucket.logs")
		if httpCode(err) != http.StatusUnprocessableEntity {
			t.Fatalf("want 422, got %v", err)
		}
		if len(calls) != 0 {
			t.Fatal("AWS must not be called without credentials")
		}
	})

	addStackEnv(t, pool, v, orgID, stackID, "AWS_ACCESS_KEY_ID", "AKIATEST")
	addStackEnv(t, pool, v, orgID, stackID, "AWS_SECRET_ACCESS_KEY", "secret-test")
	addStackEnv(t, pool, v, orgID, stackID, "AWS_DEFAULT_REGION", "us-west-2")

	t.Run("admin gets the AWS properties, called with the stack credentials", func(t *testing.T) {
		status, body, err := run(admin, "aws_s3_bucket.logs")
		if err != nil || status != http.StatusOK {
			t.Fatalf("want 200, got %d %v", status, err)
		}
		if body != `{"BucketName":"my-logs"}`+"\n" && body != `{"BucketName":"my-logs"}` {
			t.Fatalf("body = %q", body)
		}
		if len(calls) != 1 {
			t.Fatalf("calls = %d", len(calls))
		}
		got := calls[0]
		if got.creds.AccessKeyID != "AKIATEST" || got.creds.SecretAccessKey != "secret-test" ||
			got.region != "us-west-2" || got.typ != "AWS::S3::Bucket" || got.ident != "my-logs" {
			t.Fatalf("fetch args = %+v", got)
		}
	})

	t.Run("unsupported resource type is 422", func(t *testing.T) {
		// aws_vpc has no id in the fixture; use a type that is not in the table.
		h2 := *h
		h2.reader = fakeReader{data: []byte(`{"resources":[{"mode":"managed","type":"aws_made_up","name":"x","instances":[{"attributes":{"id":"1"}}]}]}`)}
		rec, err := callAsAddress(t, h2.GetLiveResource, stackID, orgID, admin, "aws_made_up.x")
		if httpCode(err) != http.StatusUnprocessableEntity {
			t.Fatalf("want 422, got %d %v", rec.Code, err)
		}
	})

	t.Run("AWS not-found is 404 and other AWS errors are 502", func(t *testing.T) {
		fetchErr = &awsAPIError{Status: 400, Code: "ResourceNotFoundException", Message: "gone"}
		if _, _, err := run(admin, "aws_s3_bucket.logs"); httpCode(err) != http.StatusNotFound {
			t.Fatalf("want 404, got %v", err)
		}
		fetchErr = &awsAPIError{Status: 403, Code: "AccessDeniedException", Message: "no"}
		if _, _, err := run(admin, "aws_s3_bucket.logs"); httpCode(err) != http.StatusBadGateway {
			t.Fatalf("want 502, got %v", err)
		}
		fetchErr = errors.New("dial tcp: boom")
		if _, _, err := run(admin, "aws_s3_bucket.logs"); httpCode(err) != http.StatusBadGateway {
			t.Fatalf("want 502, got %v", err)
		}
		fetchErr = nil
	})

	t.Run("unrestricted stack: org member (approver) allowed", func(t *testing.T) {
		if status, _, err := run(member, "aws_s3_bucket.logs"); err != nil || status != http.StatusOK {
			t.Fatalf("want 200, got %d %v", status, err)
		}
	})

	// Restrict the stack: only `viewer` is listed, as a viewer.
	addStackMember(t, pool, stackID, viewer, "viewer")
	before := len(calls)

	t.Run("restricted stack: stack viewer is forbidden", func(t *testing.T) {
		if _, _, err := run(viewer, "aws_s3_bucket.logs"); httpCode(err) != http.StatusForbidden {
			t.Fatalf("want 403, got %v", err)
		}
	})
	t.Run("restricted stack: unlisted org member is refused", func(t *testing.T) {
		if _, _, err := run(member, "aws_s3_bucket.logs"); !deniedByAccess(err) {
			t.Fatalf("want access refusal, got %v", err)
		}
	})
	t.Run("restricted stack: org admin allowed", func(t *testing.T) {
		if status, _, err := run(admin, "aws_s3_bucket.logs"); err != nil || status != http.StatusOK {
			t.Fatalf("want 200, got %d %v", status, err)
		}
	})
	if got := len(calls) - before; got != 1 {
		t.Fatalf("AWS calls in restricted section = %d, want 1 (admin only)", got)
	}
}

// callAsAddress is callAs with a chosen resource address in the query.
func callAsAddress(t *testing.T, call func(c echo.Context) error, stackID, orgID, userID, address string) (*httptest.ResponseRecorder, error) {
	t.Helper()
	e := echo.New()
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/?address="+url.QueryEscape(address), nil)
	c := e.NewContext(req, rec)
	c.SetParamNames("id")
	c.SetParamValues(stackID)
	c.Set("orgID", orgID)
	c.Set("userID", userID)
	return rec, call(c)
}

// httpCode returns the status of an echo HTTPError, or 0 for nil / other errors.
func httpCode(err error) int {
	var he *echo.HTTPError
	if errors.As(err, &he) {
		return he.Code
	}
	return 0
}
