// SPDX-License-Identifier: AGPL-3.0-or-later
package storage

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/minio/minio-go/v7"
	"github.com/ponack/crucible-iap/internal/config"
)

// realCachePaths are the files OpenTofu 1.9.0 wrote under TF_PLUGIN_CACHE_DIR
// for `tofu init` with hashicorp/null 3.2.3 and hashicorp/random 3.6.3 in the
// runner image (flagged assumption A7: the segment class covers real paths).
var realCachePaths = []string{
	"registry.opentofu.org/hashicorp/null/3.2.3/linux_amd64/README.md",
	"registry.opentofu.org/hashicorp/null/3.2.3/linux_amd64/CHANGELOG.md",
	"registry.opentofu.org/hashicorp/null/3.2.3/linux_amd64/LICENSE",
	"registry.opentofu.org/hashicorp/null/3.2.3/linux_amd64/terraform-provider-null",
	"registry.opentofu.org/hashicorp/random/3.6.3/linux_amd64/README.md",
	"registry.opentofu.org/hashicorp/random/3.6.3/linux_amd64/CHANGELOG.md",
	"registry.opentofu.org/hashicorp/random/3.6.3/linux_amd64/LICENSE",
	"registry.opentofu.org/hashicorp/random/3.6.3/linux_amd64/terraform-provider-random",
}

func TestProviderCacheKey_Valid(t *testing.T) {
	org := uuid.NewString()
	valid := append([]string{
		"registry.example.com:8443/acme/foo/1.0.0+build.1/linux_amd64/terraform-provider-foo_v1.0.0+build.1",
		"registry.opentofu.org/hashicorp/null/3.2.3/linux_amd64/terraform-provider-null_v3.2.3",
		"host/ns@x/ty~pe/1.0.0/linux_amd64/p",
		strings.Repeat("a", 1024),
	}, realCachePaths...)
	for _, rel := range valid {
		got, err := ProviderCacheKey(org, rel)
		if err != nil {
			t.Errorf("ProviderCacheKey(%q) rejected: %v", rel, err)
			continue
		}
		if want := "provider-cache/" + org + "/" + rel; got != want {
			t.Errorf("ProviderCacheKey(%q) = %q, want %q", rel, got, want)
		}
	}
}

func TestProviderCacheKey_Invalid(t *testing.T) {
	org := uuid.NewString()
	invalid := []string{
		"", "..", "../x", "a/../b", "a/..", "./a", "a/./b", "/abs", "a//b", "a/", `a\b`,
		"a%2fb", "%2e%2e/x", "a b", "a\x00b", "a\nb", "a\tb", strings.Repeat("a", 1025),
	}
	for _, rel := range invalid {
		if got, err := ProviderCacheKey(org, rel); !errors.Is(err, ErrInvalidCacheKey) || got != "" {
			t.Errorf("ProviderCacheKey(%q) = %q, %v; want ErrInvalidCacheKey", rel, got, err)
		}
	}
}

func TestProviderCacheKey_InvalidOrg(t *testing.T) {
	id := uuid.NewString()
	for _, org := range []string{"", "../x", "not-a-uuid", "{" + id + "}", id + "/", id + "/..", "urn:uuid:" + id} {
		if got, err := ProviderCacheKey(org, "a/b"); !errors.Is(err, ErrInvalidCacheKey) || got != "" {
			t.Errorf("ProviderCacheKey(org=%q) = %q, %v; want ErrInvalidCacheKey", org, got, err)
		}
	}
}

// minioClient builds a client against TEST_MINIO_ENDPOINT or skips.
func minioClient(t *testing.T) *Client {
	t.Helper()
	endpoint := os.Getenv("TEST_MINIO_ENDPOINT")
	if endpoint == "" {
		t.Skip("TEST_MINIO_ENDPOINT not set — skipping real object storage test")
	}
	c, err := New(&config.Config{
		MinioEndpoint:        endpoint,
		MinioAccessKey:       os.Getenv("TEST_MINIO_ACCESS_KEY"),
		MinioSecretKey:       os.Getenv("TEST_MINIO_SECRET_KEY"),
		MinioBucketState:     "cache-test-state",
		MinioBucketArtifacts: "cache-test-artifacts",
	})
	if err != nil {
		t.Fatalf("storage.New: %v", err)
	}
	return c
}

func putCache(t *testing.T, c *Client, org, rel, body string) {
	t.Helper()
	if err := c.PutProviderCache(context.Background(), org, rel, strings.NewReader(body), int64(len(body))); err != nil {
		t.Fatalf("PutProviderCache(%s): %v", rel, err)
	}
}

func TestProviderCacheMinIO_Isolation(t *testing.T) {
	c := minioClient(t)
	ctx := context.Background()
	orgA, orgB := uuid.NewString(), uuid.NewString()
	rel := realCachePaths[3]

	putCache(t, c, orgA, rel, "bytes-of-A")

	keysA, err := c.ListProviderCache(ctx, orgA, "linux_amd64")
	if err != nil || len(keysA) != 1 || keysA[0] != rel {
		t.Fatalf("A list = %v, %v", keysA, err)
	}
	if keysB, err := c.ListProviderCache(ctx, orgB, ""); err != nil || len(keysB) != 0 {
		t.Fatalf("B list = %v, %v; want empty", keysB, err)
	}
	if _, err := c.GetProviderCache(ctx, orgB, rel); !errors.Is(err, ErrCacheMiss) {
		t.Fatalf("B get err = %v, want ErrCacheMiss", err)
	}

	// B writes the same rel; A's object is untouched.
	putCache(t, c, orgB, rel, "bytes-of-B")
	for org, want := range map[string]string{orgA: "bytes-of-A", orgB: "bytes-of-B"} {
		r, err := c.GetProviderCache(ctx, org, rel)
		if err != nil {
			t.Fatalf("get %s: %v", org, err)
		}
		got, _ := io.ReadAll(r)
		r.Close()
		if !bytes.Equal(got, []byte(want)) {
			t.Fatalf("org %s object = %q, want %q", org, got, want)
		}
	}
}

func TestProviderCacheMinIO_Miss(t *testing.T) {
	c := minioClient(t)
	_, err := c.GetProviderCache(context.Background(), uuid.NewString(), "no/such/key")
	if !errors.Is(err, ErrCacheMiss) {
		t.Fatalf("err = %v, want ErrCacheMiss", err)
	}
	if _, err := c.GetProviderCache(context.Background(), uuid.NewString(), "../x"); !errors.Is(err, ErrInvalidCacheKey) {
		t.Fatalf("invalid key err = %v, want ErrInvalidCacheKey", err)
	}
}

func TestProviderCacheMinIO_LegacyIgnored(t *testing.T) {
	c := minioClient(t)
	ctx := context.Background()
	orgA, orgB := uuid.NewString(), uuid.NewString()
	legacy := "provider-cache/registry.opentofu.org/hashicorp/null/3.2.3/linux_amd64/terraform-provider-null_v3.2.3"
	rel := strings.TrimPrefix(legacy, "provider-cache/")

	if _, err := c.mc.PutObject(ctx, c.bucketArtifacts, legacy, strings.NewReader("planted"), 7,
		minio.PutObjectOptions{}); err != nil {
		t.Fatalf("write legacy object: %v", err)
	}

	for _, org := range []string{orgA, orgB} {
		if keys, err := c.ListProviderCache(ctx, org, ""); err != nil || len(keys) != 0 {
			t.Fatalf("org %s list = %v, %v; legacy object must not be listed", org, keys, err)
		}
		if _, err := c.GetProviderCache(ctx, org, rel); !errors.Is(err, ErrCacheMiss) {
			t.Fatalf("org %s get err = %v; legacy object must not be served", org, err)
		}
	}
	// Even an org-scoped write at the same rel leaves the legacy object alone.
	putCache(t, c, orgA, rel, "bytes-of-A")
	if _, err := c.mc.StatObject(ctx, c.bucketArtifacts, legacy, minio.StatObjectOptions{}); err != nil {
		t.Fatalf("legacy object no longer exists: %v", err)
	}
}
