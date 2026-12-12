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
	"github.com/labstack/echo/v4"
	"github.com/ponack/crucible-iap/internal/auth"
	"github.com/ponack/crucible-iap/internal/statebackend"
	"github.com/ponack/crucible-iap/internal/testutil"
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
