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

type liveResourceFixture struct {
	t                     *testing.T
	pool                  *pgxpool.Pool
	vault                 *vault.Vault
	handler               *Handler
	orgID, stackID        string
	admin, member, viewer string
	calls                 []liveCall
	fetchErr              error
}

func newLiveResourceFixture(t *testing.T) *liveResourceFixture {
	t.Helper()
	f := &liveResourceFixture{t: t, pool: testutil.Pool(t), vault: vault.NewWithSalt("test-secret", []byte("test-salt"))}
	f.orgID = testutil.InsertOrg(t, f.pool)
	f.stackID = testutil.InsertStack(t, f.pool, f.orgID)
	f.admin = testutil.InsertUser(t, f.pool)
	f.member = testutil.InsertUser(t, f.pool)
	f.viewer = testutil.InsertUser(t, f.pool)
	addOrgMember(t, f.pool, f.orgID, f.admin, "admin")
	addOrgMember(t, f.pool, f.orgID, f.member, "member")
	addOrgMember(t, f.pool, f.orgID, f.viewer, "member")
	f.handler = &Handler{
		pool:   f.pool,
		vault:  f.vault,
		reader: fakeReader{data: []byte(identityState)},
		liveFetch: func(_ context.Context, c awsCreds, region, typ, id string) (json.RawMessage, error) {
			f.calls = append(f.calls, liveCall{c, region, typ, id})
			if f.fetchErr != nil {
				return nil, f.fetchErr
			}
			return json.RawMessage(`{"BucketName":"my-logs"}`), nil
		},
	}
	return f
}

func (f *liveResourceFixture) addCredentials(t *testing.T) {
	t.Helper()
	addStackEnv(t, f.pool, f.vault, f.orgID, f.stackID, "AWS_ACCESS_KEY_ID", "AKIATEST")
	addStackEnv(t, f.pool, f.vault, f.orgID, f.stackID, "AWS_SECRET_ACCESS_KEY", "secret-test")
	addStackEnv(t, f.pool, f.vault, f.orgID, f.stackID, "AWS_DEFAULT_REGION", "us-west-2")
}

func (f *liveResourceFixture) run(userID, address string) (int, string, error) {
	rec, err := callAsAddress(f.t, f.handler.GetLiveResource, f.stackID, f.orgID, userID, address)
	return rec.Code, rec.Body.String(), err
}

func TestGetLiveResourceRequiresCredentials(t *testing.T) {
	f := newLiveResourceFixture(t)
	_, _, err := f.run(f.admin, "aws_s3_bucket.logs")
	if httpCode(err) != http.StatusUnprocessableEntity {
		t.Fatalf("want 422, got %v", err)
	}
	if len(f.calls) != 0 {
		t.Fatal("AWS must not be called without credentials")
	}
}

func TestGetLiveResourceReturnsProperties(t *testing.T) {
	f := newLiveResourceFixture(t)
	f.addCredentials(t)
	status, body, err := f.run(f.admin, "aws_s3_bucket.logs")
	if err != nil || status != http.StatusOK {
		t.Fatalf("want 200, got %d %v", status, err)
	}
	if body != `{"BucketName":"my-logs"}`+"\n" && body != `{"BucketName":"my-logs"}` {
		t.Fatalf("body = %q", body)
	}
	if len(f.calls) != 1 {
		t.Fatalf("calls = %d", len(f.calls))
	}
	got := f.calls[0]
	if got.creds.AccessKeyID != "AKIATEST" || got.creds.SecretAccessKey != "secret-test" ||
		got.region != "us-west-2" || got.typ != "AWS::S3::Bucket" || got.ident != "my-logs" {
		t.Fatalf("fetch args = %+v", got)
	}
}

func TestGetLiveResourceRejectsUnsupportedTypes(t *testing.T) {
	f := newLiveResourceFixture(t)
	h2 := *f.handler
	h2.reader = fakeReader{data: []byte(`{"resources":[{"mode":"managed","type":"aws_made_up","name":"x","instances":[{"attributes":{"id":"1"}}]}]}`)}
	rec, err := callAsAddress(t, h2.GetLiveResource, f.stackID, f.orgID, f.admin, "aws_made_up.x")
	if httpCode(err) != http.StatusUnprocessableEntity {
		t.Fatalf("want 422, got %d %v", rec.Code, err)
	}
}

func TestGetLiveResourceMapsAWSErrors(t *testing.T) {
	f := newLiveResourceFixture(t)
	f.addCredentials(t)
	cases := []struct {
		name string
		err  error
		code int
	}{
		{"not found", &awsAPIError{Status: 400, Code: "ResourceNotFoundException", Message: "gone"}, http.StatusNotFound},
		{"AWS failure", &awsAPIError{Status: 403, Code: "AccessDeniedException", Message: "no"}, http.StatusBadGateway},
		{"transport failure", errors.New("dial tcp: boom"), http.StatusBadGateway},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f.fetchErr = tc.err
			if _, _, err := f.run(f.admin, "aws_s3_bucket.logs"); httpCode(err) != tc.code {
				t.Fatalf("want %d, got %v", tc.code, err)
			}
		})
	}
}

func TestGetLiveResourceEnforcesStackRoles(t *testing.T) {
	f := newLiveResourceFixture(t)
	f.addCredentials(t)
	if status, _, err := f.run(f.member, "aws_s3_bucket.logs"); err != nil || status != http.StatusOK {
		t.Fatalf("want unrestricted approver role to pass, got %d %v", status, err)
	}
	addStackMember(t, f.pool, f.stackID, f.viewer, "viewer")
	before := len(f.calls)
	if _, _, err := f.run(f.viewer, "aws_s3_bucket.logs"); httpCode(err) != http.StatusForbidden {
		t.Fatalf("want stack viewer to get 403, got %v", err)
	}
	if _, _, err := f.run(f.member, "aws_s3_bucket.logs"); !deniedByAccess(err) {
		t.Fatalf("want unlisted org member to be refused, got %v", err)
	}
	if status, _, err := f.run(f.admin, "aws_s3_bucket.logs"); err != nil || status != http.StatusOK {
		t.Fatalf("want org admin to pass, got %d %v", status, err)
	}
	if got := len(f.calls) - before; got != 1 {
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
