// SPDX-License-Identifier: AGPL-3.0-or-later
package server

import (
	"bytes"
	"context"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/ponack/crucible-iap/internal/config"
	"github.com/ponack/crucible-iap/internal/storage"
	"github.com/ponack/crucible-iap/internal/testutil"
)

// Two organisations may publish the same coordinates. Each must keep its own
// file. Needs a real object store, like the other storage tests.
func TestRegistry_SameCoordinatesStayPerOrg(t *testing.T) {
	endpoint := os.Getenv("TEST_MINIO_ENDPOINT")
	if endpoint == "" {
		t.Skip("TEST_MINIO_ENDPOINT not set — skipping real object storage test")
	}
	pool := testutil.Pool(t)
	cfg := &config.Config{SecretKey: scopeSecret, BaseURL: "http://localhost",
		MinioEndpoint: endpoint, MinioAccessKey: os.Getenv("TEST_MINIO_ACCESS_KEY"),
		MinioSecretKey: os.Getenv("TEST_MINIO_SECRET_KEY"), MinioBucketState: "test-state", MinioBucketArtifacts: "test-artifacts"}
	store, err := storage.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	s := New(cfg, pool, store, nil, nil, nil, nil)
	victim, attacker := scopeFixture(t, pool), scopeFixture(t, pool)
	t.Cleanup(func() {
		for _, table := range []string{"registry_modules", "registry_providers"} {
			_, _ = pool.Exec(context.Background(), `DELETE FROM `+table+` WHERE org_id = ANY($1)`, []string{victim.org, attacker.org})
		}
	})

	do := func(req *http.Request, token string) *httptest.ResponseRecorder {
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		s.echo.ServeHTTP(rec, req)
		return rec
	}
	publish := func(token, path, field, content string, fields map[string]string) {
		var body bytes.Buffer
		w := multipart.NewWriter(&body)
		for k, v := range fields {
			_ = w.WriteField(k, v)
		}
		f, _ := w.CreateFormFile(field, "upload")
		_, _ = f.Write([]byte(content))
		_ = w.Close()
		req := httptest.NewRequest(http.MethodPost, path, &body)
		req.Header.Set("Content-Type", w.FormDataContentType())
		if rec := do(req, token); rec.Code != http.StatusCreated {
			t.Fatalf("publish %s: %d %s", path, rec.Code, rec.Body)
		}
	}

	module := map[string]string{"namespace": "acme", "name": "vpc", "provider": "aws", "version": "1.0.0"}
	provider := map[string]string{"namespace": "acme", "type": "cloud", "version": "1.0.0", "os": "linux", "arch": "amd64"}
	for _, o := range []struct {
		org     scopeOrg
		content string
	}{{victim, "victim"}, {attacker, "attacker"}} {
		publish(o.org.token, "/api/v1/registry/modules", "module", o.content, module)
		publish(o.org.token, "/api/v1/registry/providers", "provider", o.content, provider)
	}

	for _, path := range []string{
		"/registry/v1/modules/acme/vpc/aws/1.0.0/archive",
		"/registry/v1/providers/acme/cloud/1.0.0/archive/linux/amd64",
	} {
		rec := do(httptest.NewRequest(http.MethodGet, path, nil), victim.token)
		if rec.Code != http.StatusOK || rec.Body.String() != "victim" {
			t.Errorf("%s: %d %q, want the victim's own file", path, rec.Code, rec.Body)
		}
	}
}
