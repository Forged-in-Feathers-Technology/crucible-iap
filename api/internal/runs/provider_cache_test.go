// SPDX-License-Identifier: AGPL-3.0-or-later
package runs

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
	"github.com/ponack/crucible-iap/internal/auth"
	"github.com/ponack/crucible-iap/internal/config"
	"github.com/ponack/crucible-iap/internal/storage"
	"github.com/ponack/crucible-iap/internal/testutil"
)

const cacheTestSecret = "provider-cache-test-secret-0123456789"

// fakeCache stores objects under the real storage.ProviderCacheKey and records
// every call, so tests can assert that rejected requests never reach storage.
type fakeCache struct {
	mu    sync.Mutex
	objs  map[string][]byte
	calls int
}

func newFakeCache() *fakeCache { return &fakeCache{objs: map[string][]byte{}} }

func (f *fakeCache) ListProviderCache(_ context.Context, orgID, platform string) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	prefix, err := storage.ProviderCacheKey(orgID, "x")
	if err != nil {
		return nil, err
	}
	prefix = strings.TrimSuffix(prefix, "x")
	var out []string
	for k := range f.objs {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		rel := strings.TrimPrefix(k, prefix)
		if platform == "" || strings.Contains(rel, "/"+platform+"/") {
			out = append(out, rel)
		}
	}
	sort.Strings(out)
	return out, nil
}

func (f *fakeCache) GetProviderCache(_ context.Context, orgID, rel string) (io.ReadCloser, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	key, err := storage.ProviderCacheKey(orgID, rel)
	if err != nil {
		return nil, err
	}
	b, ok := f.objs[key]
	if !ok {
		return nil, storage.ErrCacheMiss
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func (f *fakeCache) PutProviderCache(_ context.Context, orgID, rel string, r io.Reader, _ int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	key, err := storage.ProviderCacheKey(orgID, rel)
	if err != nil {
		return err
	}
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	f.objs[key] = b
	return nil
}

func (f *fakeCache) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// cacheRouter builds the router exactly like the server: the internal group
// with RunnerAuthMiddleware, then RegisterProviderCacheRoutes.
func cacheRouter(t *testing.T) (*echo.Echo, *fakeCache) {
	t.Helper()
	pool := testutil.Pool(t)
	h := NewHandler(pool, &config.Config{SecretKey: cacheTestSecret}, nil, nil, nil)
	fake := newFakeCache()
	h.cache = fake
	e := echo.New()
	internal := e.Group("/api/v1/internal")
	internal.Use(auth.RunnerAuthMiddleware(cacheTestSecret))
	h.RegisterProviderCacheRoutes(internal)
	return e, fake
}

// jobToken mints a token the way worker.issueJobToken does.
func jobToken(t *testing.T, runID, stackID string) string {
	t.Helper()
	tok, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"run_id":   runID,
		"stack_id": stackID,
		"iss":      "crucible",
		"aud":      []string{"runner"},
		"iat":      time.Now().Unix(),
		"exp":      time.Now().Add(time.Hour).Unix(),
	}).SignedString([]byte(cacheTestSecret))
	if err != nil {
		t.Fatalf("sign job token: %v", err)
	}
	return tok
}

func cacheDo(e *echo.Echo, method, target, token string, body []byte, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, target, bytes.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	return rec
}

func listKeys(t *testing.T, rec *httptest.ResponseRecorder) []string {
	t.Helper()
	if rec.Code != http.StatusOK {
		t.Fatalf("list status = %d, body %q", rec.Code, rec.Body.String())
	}
	var out struct {
		Keys []string `json:"keys"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	return out.Keys
}

const cacheBase = "/api/v1/internal/provider-cache"

const cacheTestRel = "registry.opentofu.org/hashicorp/null/3.2.3/linux_amd64/terraform-provider-null_v3.2.3"

type cacheOrg struct{ orgID, token string }

func newCacheOrg(t *testing.T) cacheOrg {
	t.Helper()
	pool := testutil.Pool(t)
	orgID := testutil.InsertOrg(t, pool)
	stackID := testutil.InsertStack(t, pool, orgID)
	return cacheOrg{orgID: orgID, token: jobToken(t, uuid.NewString(), stackID)}
}

func TestProviderCacheRoutes_OrgIsolation(t *testing.T) {
	e, _ := cacheRouter(t)
	a, b := newCacheOrg(t), newCacheOrg(t)

	if rec := cacheDo(e, http.MethodPut, cacheBase+"/"+cacheTestRel, a.token, []byte("bytes-of-A"), nil); rec.Code != http.StatusNoContent {
		t.Fatalf("A put = %d, body %q", rec.Code, rec.Body.String())
	}
	rec := cacheDo(e, http.MethodGet, cacheBase+"/"+cacheTestRel, a.token, nil, nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "bytes-of-A" {
		t.Fatalf("A get = %d %q", rec.Code, rec.Body.String())
	}
	keys := listKeys(t, cacheDo(e, http.MethodGet, cacheBase+"?platform=linux_amd64", a.token, nil, nil))
	if len(keys) != 1 || keys[0] != cacheTestRel {
		t.Fatalf("A list = %v", keys)
	}

	// Org B sees nothing of A's.
	if keys := listKeys(t, cacheDo(e, http.MethodGet, cacheBase+"?platform=linux_amd64", b.token, nil, nil)); len(keys) != 0 {
		t.Fatalf("B list = %v, want empty", keys)
	}
	if rec := cacheDo(e, http.MethodGet, cacheBase+"/"+cacheTestRel, b.token, nil, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("B get = %d, want 404", rec.Code)
	}

	// B writes the same rel; A's entry is not overwritten.
	if rec := cacheDo(e, http.MethodPut, cacheBase+"/"+cacheTestRel, b.token, []byte("bytes-of-B"), nil); rec.Code != http.StatusNoContent {
		t.Fatalf("B put = %d", rec.Code)
	}
	if rec := cacheDo(e, http.MethodGet, cacheBase+"/"+cacheTestRel, a.token, nil, nil); rec.Body.String() != "bytes-of-A" {
		t.Fatalf("A entry changed to %q", rec.Body.String())
	}
	if rec := cacheDo(e, http.MethodGet, cacheBase+"/"+cacheTestRel, b.token, nil, nil); rec.Body.String() != "bytes-of-B" {
		t.Fatalf("B entry = %q", rec.Body.String())
	}
}

func TestProviderCacheRoutes_OrgNotFromRequest(t *testing.T) {
	e, _ := cacheRouter(t)
	a, b := newCacheOrg(t), newCacheOrg(t)

	if rec := cacheDo(e, http.MethodPut, cacheBase+"/"+cacheTestRel, b.token, []byte("bytes-of-B"), nil); rec.Code != http.StatusNoContent {
		t.Fatalf("B put = %d", rec.Code)
	}

	hdr := map[string]string{"X-Org-ID": b.orgID, "X-Organization-ID": b.orgID}
	q := "?org_id=" + b.orgID + "&org=" + b.orgID + "&orgID=" + b.orgID
	if keys := listKeys(t, cacheDo(e, http.MethodGet, cacheBase+q, a.token, nil, hdr)); len(keys) != 0 {
		t.Fatalf("A list with B's org hints = %v, want empty", keys)
	}
	if rec := cacheDo(e, http.MethodGet, cacheBase+"/"+cacheTestRel+q, a.token, nil, hdr); rec.Code != http.StatusNotFound {
		t.Fatalf("A get with B's org hints = %d, want 404", rec.Code)
	}
	// An org ID inside the path is just another segment: it never selects the org.
	if rec := cacheDo(e, http.MethodGet, cacheBase+"/"+b.orgID+"/"+cacheTestRel, a.token, nil, hdr); rec.Code != http.StatusNotFound {
		t.Fatalf("A get with B's org in path = %d, want 404", rec.Code)
	}
}

func TestProviderCacheRoutes_Traversal(t *testing.T) {
	e, fake := cacheRouter(t)
	a := newCacheOrg(t)

	cases := map[string]string{
		"dotdot-first":    "../x",
		"dotdot-middle":   "a/../../b",
		"dot-segment":     "a/./b",
		"encoded-dotdot":  "%2e%2e/x",
		"encoded-slash":   "..%2fx",
		"encoded-mid":     "a%2f..%2fb",
		"leading-slash":   "/abs/x",
		"empty-segment":   "a//b",
		"backslash":       "a%5cb",
		"nul":             "a%00b",
		"over-1024-bytes": strings.Repeat("a", 1025),
	}
	for name, rel := range cases {
		for _, method := range []string{http.MethodGet, http.MethodPut} {
			t.Run(name+"/"+method, func(t *testing.T) {
				before := fake.callCount()
				rec := cacheDo(e, method, cacheBase+"/"+rel, a.token, []byte("x"), nil)
				if rec.Code != http.StatusBadRequest {
					t.Fatalf("%s %q = %d, want 400", method, rel, rec.Code)
				}
				if fake.callCount() != before {
					t.Fatalf("%s %q reached the store", method, rel)
				}
			})
		}
	}
}

func TestProviderCacheRoutes_NoToken(t *testing.T) {
	e, fake := cacheRouter(t)
	for _, method := range []string{http.MethodGet, http.MethodPut} {
		if rec := cacheDo(e, method, cacheBase+"/"+cacheTestRel, "", []byte("x"), nil); rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s without token = %d, want 401", method, rec.Code)
		}
	}
	if rec := cacheDo(e, http.MethodGet, cacheBase, "", nil, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("list without token = %d, want 401", rec.Code)
	}
	if fake.callCount() != 0 {
		t.Fatalf("store reached %d times without a token", fake.callCount())
	}
}

func TestProviderCacheRoutes_UnknownStack(t *testing.T) {
	e, fake := cacheRouter(t)
	tok := jobToken(t, uuid.NewString(), uuid.NewString())
	for _, c := range []struct{ method, target string }{
		{http.MethodGet, cacheBase},
		{http.MethodGet, cacheBase + "/" + cacheTestRel},
		{http.MethodPut, cacheBase + "/" + cacheTestRel},
	} {
		if rec := cacheDo(e, c.method, c.target, tok, []byte("x"), nil); rec.Code != http.StatusForbidden {
			t.Fatalf("%s %s with unknown stack = %d, want 403", c.method, c.target, rec.Code)
		}
	}
	if fake.callCount() != 0 {
		t.Fatalf("store reached %d times for an unknown stack", fake.callCount())
	}
}
