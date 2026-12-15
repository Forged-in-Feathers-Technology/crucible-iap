// SPDX-License-Identifier: AGPL-3.0-or-later
package state

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/labstack/echo/v4"
	"github.com/ponack/crucible-iap/internal/auth"
	"github.com/ponack/crucible-iap/internal/statebackend"
	"github.com/ponack/crucible-iap/internal/testutil"
	"github.com/ponack/crucible-iap/internal/tokenauth"
)

type fakeReader struct {
	data []byte
	err  error
}

func (f fakeReader) Read(context.Context, string) ([]byte, error) { return f.data, f.err }

func callGet(t *testing.T, r stateReader, stackID string) (*httptest.ResponseRecorder, error) {
	t.Helper()
	e := echo.New()
	req := httptest.NewRequest(http.MethodGet, "/api/v1/state/"+stackID, nil)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	c.SetPath("/api/v1/state/:stackID")
	c.SetParamNames("stackID")
	c.SetParamValues(stackID)
	h := &Handler{reader: r}
	return rec, h.Get(c)
}

func TestGet_MissingStateIs409(t *testing.T) {
	missing := &statebackend.MissingStateError{Versions: 2, LastSerial: 9, LastAt: time.Unix(0, 0)}
	_, err := callGet(t, fakeReader{err: missing}, "s1")
	var he *echo.HTTPError
	if !errors.As(err, &he) || he.Code != http.StatusConflict {
		t.Fatalf("want 409 HTTPError, got %v", err)
	}
	if msg, _ := he.Message.(string); !strings.Contains(msg, "state missing") {
		t.Fatalf("message %v lacks 'state missing'", he.Message)
	}
}

func TestGet_NilDataIs204(t *testing.T) {
	rec, err := callGet(t, fakeReader{}, "s1")
	if err != nil || rec.Code != http.StatusNoContent {
		t.Fatalf("want 204, got %d, %v", rec.Code, err)
	}
}

func TestGet_DataIs200(t *testing.T) {
	rec, err := callGet(t, fakeReader{data: []byte(`{"serial":1}`)}, "s1")
	if err != nil || rec.Code != http.StatusOK || rec.Body.String() != `{"serial":1}` {
		t.Fatalf("want 200 with body, got %d %q, %v", rec.Code, rec.Body.String(), err)
	}
}

func TestGet_OtherErrorIsFixed500(t *testing.T) {
	_, err := callGet(t, fakeReader{err: errors.New("dial tcp secret-bucket-url: refused")}, "s1")
	var he *echo.HTTPError
	if !errors.As(err, &he) || he.Code != http.StatusInternalServerError {
		t.Fatalf("want 500 HTTPError, got %v", err)
	}
	if he.Message != "failed to read state" {
		t.Fatalf("500 message must be fixed, got %v", he.Message)
	}
}

func notFoundReader(t *testing.T, h *Handler) {
	t.Helper()
	pool := h.pool
	h.reader = statebackend.NewReaderWithFetcher(pool, func(context.Context, string) ([]byte, error) {
		return nil, statebackend.ErrNotFound
	})
}

func TestGet_MissingWithHistoryReturns409(t *testing.T) {
	pool := testutil.Pool(t)
	stackID := testutil.InsertStack(t, pool, testutil.InsertOrg(t, pool))
	id := uuid.New().String()
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO state_versions (id, stack_id, serial, storage_key, resource_count)
		VALUES ($1, $2, 12, $3, 4)
	`, id, stackID, stackID+"/versions/"+id+".json"); err != nil {
		t.Fatal(err)
	}
	h := &Handler{pool: pool}
	notFoundReader(t, h)

	e := echo.New()
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	c := e.NewContext(req, httptest.NewRecorder())
	c.SetParamNames("stackID")
	c.SetParamValues(stackID)
	err := h.Get(c)
	var he *echo.HTTPError
	if !errors.As(err, &he) || he.Code != http.StatusConflict {
		t.Fatalf("want 409, got %v", err)
	}
	msg, _ := he.Message.(string)
	if !strings.Contains(msg, "1 recorded version,") || !strings.Contains(msg, "last serial 12") {
		t.Fatalf("unexpected message %q", msg)
	}
}

func TestGet_NewStackReturns204(t *testing.T) {
	pool := testutil.Pool(t)
	stackID := testutil.InsertStack(t, pool, testutil.InsertOrg(t, pool))
	h := &Handler{pool: pool}
	notFoundReader(t, h)

	e := echo.New()
	rec := httptest.NewRecorder()
	c := e.NewContext(httptest.NewRequest(http.MethodGet, "/", nil), rec)
	c.SetParamNames("stackID")
	c.SetParamValues(stackID)
	if err := h.Get(c); err != nil || rec.Code != http.StatusNoContent {
		t.Fatalf("want 204, got %d, %v", rec.Code, err)
	}
}

func TestPurgeActor_Runner(t *testing.T) {
	c := echo.New().NewContext(httptest.NewRequest(http.MethodDelete, "/", nil), httptest.NewRecorder())
	c.Set(auth.StateActorTypeKey, "runner")
	if typ, id := purgeActor(c); typ != "runner" || id != "" {
		t.Fatalf("got %q, %q", typ, id)
	}
}

func TestPurgeActor_StackToken(t *testing.T) {
	c := echo.New().NewContext(httptest.NewRequest(http.MethodDelete, "/", nil), httptest.NewRecorder())
	c.Set(auth.StateActorTypeKey, "stack_token")
	c.Set(auth.StateActorIDKey, "tok-1")
	if typ, id := purgeActor(c); typ != "stack_token" || id != "tok-1" {
		t.Fatalf("got %q, %q", typ, id)
	}
}

func TestPurgeActor_FallbackWithoutMiddleware(t *testing.T) {
	c := echo.New().NewContext(httptest.NewRequest(http.MethodDelete, "/", nil), httptest.NewRecorder())
	if typ, id := purgeActor(c); typ != "state_credential" || id != "" {
		t.Fatalf("got %q, %q", typ, id)
	}
}

// callListResources runs ListResources for stackID as a member of orgID.
func callListResources(t *testing.T, h *Handler, stackID, orgID string) (*httptest.ResponseRecorder, error) {
	t.Helper()
	e := echo.New()
	rec := httptest.NewRecorder()
	c := e.NewContext(httptest.NewRequest(http.MethodGet, "/", nil), rec)
	c.SetParamNames("id")
	c.SetParamValues(stackID)
	c.Set("orgID", orgID)
	// These cases exercise the state reader and the org check, not stack-level
	// RBAC (covered in access_test.go), so call as a service-account token, which
	// skips the per-stack role lookup.
	c.Set("saRole", "admin")
	return rec, h.ListResources(c)
}

// ListResources fakes need a real stack row for the org-membership check, so
// they run against the test database like the other DB-backed cases.
func TestListResources_FakeReader(t *testing.T) {
	pool := testutil.Pool(t)
	orgID := testutil.InsertOrg(t, pool)
	stackID := testutil.InsertStack(t, pool, orgID)

	t.Run("missing is 409 with state missing", func(t *testing.T) {
		missing := &statebackend.MissingStateError{Versions: 3, LastSerial: 7, LastAt: time.Unix(0, 0)}
		_, err := callListResources(t, &Handler{pool: pool, reader: fakeReader{err: missing}}, stackID, orgID)
		var he *echo.HTTPError
		if !errors.As(err, &he) || he.Code != http.StatusConflict {
			t.Fatalf("want 409, got %v", err)
		}
		if msg, _ := he.Message.(string); !strings.Contains(msg, "state missing") {
			t.Fatalf("message %v lacks 'state missing'", he.Message)
		}
	})

	t.Run("other error is a fixed 500", func(t *testing.T) {
		boom := errors.New("dial tcp secret-bucket-url: refused")
		_, err := callListResources(t, &Handler{pool: pool, reader: fakeReader{err: boom}}, stackID, orgID)
		var he *echo.HTTPError
		if !errors.As(err, &he) || he.Code != http.StatusInternalServerError {
			t.Fatalf("want 500, got %v", err)
		}
		if he.Message != "failed to read state" {
			t.Fatalf("500 message must be fixed, got %v", he.Message)
		}
	})

	t.Run("nil data is an empty JSON array", func(t *testing.T) {
		rec, err := callListResources(t, &Handler{pool: pool, reader: fakeReader{}}, stackID, orgID)
		if err != nil || rec.Code != http.StatusOK {
			t.Fatalf("want 200, got %d, %v", rec.Code, err)
		}
		if body := strings.TrimSpace(rec.Body.String()); body != "[]" {
			t.Fatalf("want [], got %q", body)
		}
	})

	t.Run("other org cannot read", func(t *testing.T) {
		_, err := callListResources(t, &Handler{pool: pool, reader: fakeReader{data: []byte(`{}`)}}, stackID, uuid.New().String())
		var he *echo.HTTPError
		if !errors.As(err, &he) || he.Code != http.StatusNotFound {
			t.Fatalf("want 404, got %v", err)
		}
	})
}

func insertStateVersion(t *testing.T, pool *pgxpool.Pool, stackID string, serial int) {
	t.Helper()
	id := uuid.New().String()
	if _, err := pool.Exec(context.Background(), `
		INSERT INTO state_versions (id, stack_id, serial, storage_key, resource_count)
		VALUES ($1, $2, $3, $4, 1)
	`, id, stackID, serial, stackID+"/versions/"+id+".json"); err != nil {
		t.Fatal(err)
	}
}

func TestListResources_MissingWithHistoryReturns409(t *testing.T) {
	pool := testutil.Pool(t)
	orgID := testutil.InsertOrg(t, pool)
	stackID := testutil.InsertStack(t, pool, orgID)
	insertStateVersion(t, pool, stackID, 5)
	h := &Handler{pool: pool}
	notFoundReader(t, h)

	_, err := callListResources(t, h, stackID, orgID)
	var he *echo.HTTPError
	if !errors.As(err, &he) || he.Code != http.StatusConflict {
		t.Fatalf("want 409, got %v", err)
	}
	if msg, _ := he.Message.(string); !strings.Contains(msg, "state missing") || !strings.Contains(msg, "last serial 5") {
		t.Fatalf("unexpected message %q", msg)
	}
}

func TestListResources_NewStackIsEmptyList(t *testing.T) {
	pool := testutil.Pool(t)
	orgID := testutil.InsertOrg(t, pool)
	stackID := testutil.InsertStack(t, pool, orgID)
	h := &Handler{pool: pool}
	notFoundReader(t, h)

	rec, err := callListResources(t, h, stackID, orgID)
	if err != nil || rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Fatalf("want 200 [], got %d %q, %v", rec.Code, rec.Body.String(), err)
	}
}

// remoteStateFixture seeds source stack A and consumer stack B the way
// stacks.AddRemoteStateSource does: a stack token minted on A and a
// stack_remote_state_sources row. It returns A's id plus the HTTP Basic
// credentials B's runner receives as CRUCIBLE_REMOTE_STATE_<SLUG>_USERNAME and
// _PASSWORD.
func remoteStateFixture(t *testing.T, pool *pgxpool.Pool) (sourceID, tokenID, raw string) {
	t.Helper()
	ctx := context.Background()
	orgID := testutil.InsertOrg(t, pool)
	sourceID = testutil.InsertStack(t, pool, orgID)
	consumerID := testutil.InsertStack(t, pool, orgID)

	raw = uuid.New().String() + uuid.New().String()
	hash, err := tokenauth.Hash(raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `
		INSERT INTO stack_tokens (stack_id, name, token_hash, hash_version)
		VALUES ($1, $2, $3, 'argon2id')
		RETURNING id
	`, sourceID, "remote-state-for-"+consumerID, hash).Scan(&tokenID); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `
		INSERT INTO stack_remote_state_sources (stack_id, source_stack_id, token_id, token_secret_enc)
		VALUES ($1, $2, $3, $4)
	`, consumerID, sourceID, tokenID, []byte("placeholder")); err != nil {
		t.Fatal(err)
	}
	return sourceID, tokenID, raw
}

// consumerGet performs the request a consumer's terraform_remote_state makes:
// GET /api/v1/state/<source> with the minted token as HTTP Basic, through the
// same route group and middleware server.go registers.
func consumerGet(t *testing.T, pool *pgxpool.Pool, sourceID, tokenID, raw string) *httptest.ResponseRecorder {
	t.Helper()
	h := &Handler{pool: pool}
	notFoundReader(t, h)

	e := echo.New()
	g := e.Group("/api/v1/state/:stackID")
	g.Use(auth.BasicAuthMiddleware(pool, "test-secret-key-for-remote-state"))
	g.GET("", h.Get)

	req := httptest.NewRequest(http.MethodGet, "/api/v1/state/"+sourceID, nil)
	req.SetBasicAuth(tokenID, raw)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	return rec
}

func TestGet_RemoteStateConsumerMissingSourceReturns409(t *testing.T) {
	pool := testutil.Pool(t)
	sourceID, tokenID, raw := remoteStateFixture(t, pool)
	insertStateVersion(t, pool, sourceID, 4)

	rec := consumerGet(t, pool, sourceID, tokenID, raw)
	if rec.Code != http.StatusConflict {
		t.Fatalf("want 409, got %d %q", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "state missing") {
		t.Fatalf("body %q lacks 'state missing'", rec.Body.String())
	}
}

func TestGet_RemoteStateConsumerNewSourceReturns204(t *testing.T) {
	pool := testutil.Pool(t)
	sourceID, tokenID, raw := remoteStateFixture(t, pool)

	rec := consumerGet(t, pool, sourceID, tokenID, raw)
	if rec.Code != http.StatusNoContent || rec.Body.Len() != 0 {
		t.Fatalf("want 204 with empty body, got %d %q", rec.Code, rec.Body.String())
	}
}
