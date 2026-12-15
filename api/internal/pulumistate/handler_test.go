// SPDX-License-Identifier: AGPL-3.0-or-later

package pulumistate

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/labstack/echo/v4"
	"github.com/ponack/crucible-iap/internal/testutil"
)

const (
	testSecret = "test-pulumi-state-signing-key"
	testPath   = RoutePrefix + "/api/stacks/crucible/project/stack"
)

type fixture struct {
	e    *echo.Echo
	pool *pgxpool.Pool
	job  jobIdentity
}

func newFixture(t *testing.T, seed bool) fixture {
	t.Helper()
	pool := testutil.Pool(t)
	org := testutil.InsertOrg(t, pool)
	stack := testutil.InsertStack(t, pool, org)
	ctx := context.Background()
	if _, err := pool.Exec(ctx, `UPDATE stacks SET tool = 'pulumi' WHERE id = $1`, stack); err != nil {
		t.Fatal(err)
	}
	run := testutil.InsertRun(t, pool, stack, "applying", "tracked")
	dispatched(t, pool, run)
	f := fixture{testRouter(pool), pool, testIdentity(stack, run)}
	if seed {
		res := f.do(t, http.MethodPost, strings.TrimSuffix(testPath, "/stack"), `{"stackName":"stack"}`)
		if res.Code != 200 {
			t.Fatalf("create status %d: %s", res.Code, res.Body)
		}
	}
	return f
}

// dispatched records what the worker or agent gate does for a managed job.
func dispatched(t *testing.T, pool *pgxpool.Pool, run string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `
		UPDATE runs r SET pulumi_dispatch_mode = 'managed', pulumi_custom_stack_name = false,
		  pulumi_dispatch_epoch = s.pulumi_backend_epoch
		FROM stacks s WHERE s.id = r.stack_id AND r.id = $1
	`, run); err != nil {
		t.Fatal(err)
	}
}

func testRouter(pool *pgxpool.Pool) *echo.Echo {
	e := echo.New()
	NewHandler(pool, testSecret, NewLegacyAdopter(pool, &legacyTestReader{})).Register(e.Group(RoutePrefix))
	return e
}

func testIdentity(stack, run string) jobIdentity {
	return jobIdentity{
		RegisteredClaims: jwt.RegisteredClaims{
			Audience: jwt.ClaimStrings{"runner"}, ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour)),
		},
		StackID: stack, RunID: run, Phase: "apply", Managed: true,
	}
}

func signed(t *testing.T, job jobIdentity, secret string) string {
	t.Helper()
	s, err := jwt.NewWithClaims(jwt.SigningMethodHS256, job).SignedString([]byte(secret))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func send(e *echo.Echo, method, path, token, encoding string, body io.Reader) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, body)
	req.Header.Set(echo.HeaderAuthorization, token)
	req.Header.Set(echo.HeaderContentEncoding, encoding)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	return rec
}

func (f fixture) do(t *testing.T, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	return send(f.e, method, path, "token "+signed(t, f.job, testSecret), "", strings.NewReader(body))
}

func (f fixture) lease(t *testing.T) (string, string) {
	t.Helper()
	f.preview(t)
	path := f.createUpdate(t)
	return path, "update-token " + jsonField(t, f.do(t, http.MethodPost, path, ""), "token")
}

func (f fixture) createUpdate(t *testing.T) string {
	t.Helper()
	res := f.do(t, http.MethodPost, testPath+"/update", `{"options":{"dryRun":false}}`)
	return testPath + "/update/" + jsonField(t, res, "updateID")
}

func jsonField(t *testing.T, rec *httptest.ResponseRecorder, part string) string {
	t.Helper()
	var body map[string]json.RawMessage
	var val string
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &body) != nil ||
		json.Unmarshal(body[part], &val) != nil || val == "" {
		t.Fatalf("want %s: status %d, %s", part, rec.Code, rec.Body)
	}
	return val
}

func assertPulumiError(t *testing.T, res *httptest.ResponseRecorder, want int) {
	t.Helper()
	var e struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	}
	if res.Code != want || json.Unmarshal(res.Body.Bytes(), &e) != nil ||
		e.Code != want || !strings.HasPrefix(e.Message, "crucible: ") {
		t.Fatalf("want CLI-shaped %d: got %d %s", want, res.Code, res.Body)
	}
}

func TestTokenAuth(t *testing.T) {
	// These cases must be rejected before a database lookup.
	e := testRouter(nil)
	valid := testIdentity(uuid.NewString(), uuid.NewString())
	for _, c := range []struct {
		name, scheme, key string
		change            func(*jobIdentity)
	}{
		{"scheme", "Bearer", testSecret, nil},
		{"key", "token", "wrong", nil},
		{"audience", "token", testSecret, func(v *jobIdentity) { v.Audience = []string{"user"} }},
		{"missing stack", "token", testSecret, func(v *jobIdentity) { v.StackID = "" }},
		{"missing grant", "token", testSecret, func(v *jobIdentity) { v.Managed = false }},
		{"missing expiry", "token", testSecret, func(v *jobIdentity) { v.ExpiresAt = nil }},
		{"expired", "token", testSecret, func(v *jobIdentity) {
			v.ExpiresAt = jwt.NewNumericDate(time.Now().Add(-time.Minute))
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			job := valid
			if c.change != nil {
				c.change(&job)
			}
			assertPulumiError(t, send(e, http.MethodGet, RoutePrefix+"/api/user",
				c.scheme+" "+signed(t, job, c.key), "", nil), http.StatusUnauthorized)
		})
	}
}

func TestCrossStackIsolation(t *testing.T) {
	a := newFixture(t, true)
	b := newFixture(t, false)
	ctx := context.Background()
	orig := json.RawMessage(`{"resources":[{"urn":"a-resource"}]}`)
	path, token := a.lease(t)
	res := send(a.e, http.MethodPatch, path+"/checkpoint", token, "",
		strings.NewReader(`{"version":3,"deployment":`+string(orig)+`}`))
	if res.Code != http.StatusOK {
		t.Fatalf("write status %d: %s", res.Code, res.Body)
	}
	for _, suffix := range []string{"", "/export"} {
		assertPulumiError(t, b.do(t, http.MethodGet, testPath+suffix, ""), http.StatusNotFound)
	}
	bad := b
	bad.job.RunID = a.job.RunID
	assertPulumiError(t, bad.do(t, http.MethodGet, testPath, ""), http.StatusUnauthorized)
	otherPath := testPath + "/update/" + uuid.NewString() + "/checkpoint"
	assertPulumiError(t, send(a.e, http.MethodPatch, otherPath, token, "", nil), http.StatusNotFound)
	state, err := (Store{a.pool}).Get(ctx, a.job.StackID)
	got, exportErr := (Store{a.pool}).Export(ctx, a.job.StackID)
	if err != nil || exportErr != nil || state.Revision != 1 || !bytes.Equal(got, orig) {
		t.Fatalf("isolated state changed: revision=%d state=%s errors=%v %v", state.Revision, got, err, exportErr)
	}
}

func TestRefusedRoutes(t *testing.T) {
	e := testRouter(nil)
	job := testIdentity(uuid.NewString(), uuid.NewString())
	token := "token " + signed(t, job, testSecret)
	update := testPath + "/update/" + uuid.NewString()
	for _, c := range []struct{ method, path string }{
		{http.MethodPost, testPath + "/encrypt"},
		{http.MethodPost, testPath + "/decrypt"},
		{http.MethodPost, testPath + "/batch-decrypt"},
		{http.MethodPost, testPath + "/import"},
		{http.MethodDelete, testPath},
		{http.MethodPatch, update + "/checkpointdelta"},
		{http.MethodPatch, update + "/checkpointverbatim"},
		{http.MethodPost, testPath + "/refresh"},
		{http.MethodGet, RoutePrefix + "/api/unknown"},
	} {
		t.Run(c.path, func(t *testing.T) {
			assertPulumiError(t, send(e, c.method, c.path, token, "", nil), http.StatusNotFound)
		})
	}
}

func TestNameValidation(t *testing.T) {
	e := testRouter(nil)
	job := testIdentity(uuid.NewString(), uuid.NewString())
	token := "token " + signed(t, job, testSecret)
	for _, path := range []string{"/../stack", "/a%2Fb/stack", "/" + strings.Repeat("a", 101) + "/stack", "//stack", "/project/", "/project/.."} {
		t.Run(path, func(t *testing.T) {
			assertPulumiError(t, send(e, http.MethodGet, RoutePrefix+"/api/stacks/crucible"+path, token, "", nil), http.StatusBadRequest)
		})
	}
}

func TestCheckpointBodyLimit(t *testing.T) {
	f := newFixture(t, true)
	path, token := f.lease(t)
	var compressed bytes.Buffer
	w := gzip.NewWriter(&compressed)
	chunk := bytes.Repeat([]byte(" "), 1<<20)
	for i := 0; i <= maxBodyBytes/len(chunk); i++ {
		if _, err := w.Write(chunk); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	assertPulumiError(t, send(f.e, http.MethodPatch, path+"/checkpoint", token, "gzip", &compressed), http.StatusRequestEntityTooLarge)
	state, err := (Store{f.pool}).Get(context.Background(), f.job.StackID)
	if err != nil || state.Revision != 0 {
		t.Fatalf("body limit was not atomic: revision=%d err=%v", state.Revision, err)
	}
}

func TestPreviewCannotInitializeResources(t *testing.T) {
	f := newFixture(t, false)
	f.job.Phase = "preview"
	path := strings.TrimSuffix(testPath, "/stack")
	for _, array := range []string{"resources", "pending_operations"} {
		res := f.do(t, http.MethodPost, path,
			`{"stackName":"stack","state":{"version":3,"deployment":{"`+array+`":[{}]}}}`)
		assertPulumiError(t, res, http.StatusBadRequest)
	}
	assertPulumiError(t, f.do(t, http.MethodGet, testPath, ""), http.StatusNotFound)
}

func TestInvalidCheckpointKeepsLastUsableState(t *testing.T) {
	f := newFixture(t, true)
	path, token := f.lease(t)
	valid := `{"resources":[{"urn":"last-usable"}]}`
	write := func(payload string) *httptest.ResponseRecorder {
		return send(f.e, http.MethodPatch, path+"/checkpoint", token, "", strings.NewReader(payload))
	}
	if res := write(`{"version":3,"deployment":` + valid + `}`); res.Code != http.StatusOK {
		t.Fatalf("write status %d: %s", res.Code, res.Body)
	}
	assertPulumiError(t, write(`{"version":3,"isInvalid":true,"deployment":{}}`), http.StatusConflict)
	assertPulumiError(t, f.do(t, http.MethodPost, testPath+"/update", realUpdate), http.StatusConflict)
	got := f.do(t, http.MethodGet, testPath+"/export", "")
	if got.Code != http.StatusOK || got.Body.String() != `{"version":3,"deployment":`+valid+`}` {
		t.Fatalf("checkpoint was lost: %d %s", got.Code, got.Body)
	}
}
