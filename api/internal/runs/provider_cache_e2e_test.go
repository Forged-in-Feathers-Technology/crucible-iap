// SPDX-License-Identifier: AGPL-3.0-or-later
package runs

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/http/httptest"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/labstack/echo/v4"
	"github.com/ponack/crucible-iap/internal/auth"
	"github.com/ponack/crucible-iap/internal/config"
	"github.com/ponack/crucible-iap/internal/storage"
	"github.com/ponack/crucible-iap/internal/testutil"
)

// roundTripDriver runs inside the runner image. It takes the cache variables
// and the three cache functions from the image's own entrypoint, so the test
// drives the code a real run executes, then does one cached `tofu init`.
const roundTripDriver = `set -u
log()  { echo "[crucible-runner] $*" >&2; }
fail() { log "ERROR: $*"; exit 1; }
eval "$(awk '
  /^PROVIDER_CACHE_DIR=/ {on=1}
  on {print}
  /^save_provider_cache\(\)/ {fn=1}
  fn && /^}/ {exit}
' /usr/local/bin/entrypoint.sh)"
dir="$(mktemp -d /workspace/e2e.XXXXXX)"
cd "${dir}"
cat > main.tf <<'TF'
terraform {
  required_providers {
    null = {
      source  = "hashicorp/null"
      version = "3.2.3"
    }
  }
}
TF
# A stack's committed .terraform.lock.hcl is what lets tofu take a provider from
# the shared cache instead of the registry; the test supplies it on later runs.
if [ -n "${E2E_LOCK_HCL:-}" ]; then printf '%s\n' "${E2E_LOCK_HCL}" > .terraform.lock.hcl; fi
export TF_PLUGIN_CACHE_DIR="${PROVIDER_CACHE_DIR}"
restore_provider_cache
tofu init -input=false -no-color
save_provider_cache
echo "-----BEGIN LOCK-----"
cat .terraform.lock.hcl
echo "-----END LOCK-----"
`

var (
	restoredRE = regexp.MustCompile(`provider cache: restored (\d+) provider`)
	uploadedRE = regexp.MustCompile(`provider cache: uploaded (\d+) new provider`)
)

// runnerRun is the parsed result of one container run.
type runnerRun struct {
	out, lock         string
	restored, uploads int
}

// lockRE captures the .terraform.lock.hcl the driver prints after init.
var lockRE = regexp.MustCompile(`(?s)-----BEGIN LOCK-----\n(.*?)\n-----END LOCK-----`)

func runCacheContainer(t *testing.T, image, apiURL, token, lock string) runnerRun {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "docker", "run", "--rm", "--network", "host",
		"-e", "CRUCIBLE_API_URL", "-e", "CRUCIBLE_JOB_TOKEN", "-e", "E2E_LOCK_HCL",
		"--entrypoint", "bash", image, "-c", roundTripDriver)
	cmd.Env = append(os.Environ(), "CRUCIBLE_API_URL="+apiURL, "CRUCIBLE_JOB_TOKEN="+token, "E2E_LOCK_HCL="+lock)
	outB, err := cmd.CombinedOutput()
	out := string(outB)
	if err != nil {
		t.Fatalf("docker run: %v\n%s", err, out)
	}
	res := runnerRun{out: out}
	if m := lockRE.FindStringSubmatch(out); m != nil {
		res.lock = m[1]
	}
	for re, dst := range map[*regexp.Regexp]*int{restoredRE: &res.restored, uploadedRE: &res.uploads} {
		m := re.FindStringSubmatch(out)
		if m == nil {
			t.Fatalf("log line %q not found in runner output:\n%s", re, out)
		}
		n, convErr := strconv.Atoi(m[1])
		if convErr != nil {
			t.Fatalf("parse %q: %v", m[1], convErr)
		}
		*dst = n
	}
	return res
}

func randBucket(t *testing.T, prefix string) string {
	t.Helper()
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		t.Fatalf("rand: %v", err)
	}
	return prefix + hex.EncodeToString(b)
}

// newE2EServer builds real storage on throwaway buckets and serves the same
// router as the server (RunnerAuthMiddleware plus RegisterProviderCacheRoutes).
func newE2EServer(t *testing.T, pool *pgxpool.Pool, endpoint string) (*storage.Client, *httptest.Server) {
	t.Helper()
	store, err := storage.New(&config.Config{
		MinioEndpoint:        endpoint,
		MinioAccessKey:       os.Getenv("TEST_MINIO_ACCESS_KEY"),
		MinioSecretKey:       os.Getenv("TEST_MINIO_SECRET_KEY"),
		MinioBucketState:     randBucket(t, "e2e-state-"),
		MinioBucketArtifacts: randBucket(t, "e2e-art-"),
	})
	if err != nil {
		t.Fatalf("storage.New: %v", err)
	}
	h := NewHandler(pool, &config.Config{SecretKey: cacheTestSecret}, nil, store, nil)
	e := echo.New()
	internal := e.Group("/api/v1/internal")
	internal.Use(auth.RunnerAuthMiddleware(cacheTestSecret))
	h.RegisterProviderCacheRoutes(internal)
	return store, httptest.NewServer(e)
}

// TestProviderCacheRunnerRoundTrip drives the real runner image, real tofu,
// real MinIO and real Postgres through the real cache routes across two orgs
// (SEC-08, D-12, D-13). Skipped unless CRUCIBLE_IT_RUNNER_IMAGE,
// TEST_MINIO_ENDPOINT and TEST_DATABASE_URL are all set.
func TestProviderCacheRunnerRoundTrip(t *testing.T) {
	image := os.Getenv("CRUCIBLE_IT_RUNNER_IMAGE")
	endpoint := os.Getenv("TEST_MINIO_ENDPOINT")
	if image == "" || endpoint == "" || os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("CRUCIBLE_IT_RUNNER_IMAGE, TEST_MINIO_ENDPOINT and TEST_DATABASE_URL must all be set")
	}
	pool := testutil.Pool(t)
	store, srv := newE2EServer(t, pool, endpoint)
	defer srv.Close()

	newOrg := func() (orgID, token string) {
		orgID = testutil.InsertOrg(t, pool)
		stackID := testutil.InsertStack(t, pool, orgID)
		return orgID, jobToken(t, uuid.NewString(), stackID)
	}
	orgA, tokA := newOrg()
	orgB, tokB := newOrg()

	a1 := runCacheContainer(t, image, srv.URL, tokA, "")
	t.Logf("org A run 1: restored=%d uploaded=%d", a1.restored, a1.uploads)
	if a1.restored != 0 || a1.uploads < 1 {
		t.Fatalf("org A run 1: restored=%d uploaded=%d, want 0 and >=1\n%s", a1.restored, a1.uploads, a1.out)
	}

	if a1.lock == "" {
		t.Fatalf("org A run 1 produced no lock file\n%s", a1.out)
	}

	b1 := runCacheContainer(t, image, srv.URL, tokB, "")
	t.Logf("org B run 1: restored=%d uploaded=%d", b1.restored, b1.uploads)
	if b1.restored != 0 || b1.uploads < 1 {
		t.Fatalf("org B run 1 restored org A's cache or uploaded nothing: restored=%d uploaded=%d\n%s", b1.restored, b1.uploads, b1.out)
	}

	a2 := runCacheContainer(t, image, srv.URL, tokA, a1.lock)
	t.Logf("org A run 2: restored=%d uploaded=%d", a2.restored, a2.uploads)
	if a2.restored < 1 || a2.uploads != 0 {
		t.Fatalf("org A run 2: restored=%d uploaded=%d, want >=1 and 0\n%s", a2.restored, a2.uploads, a2.out)
	}
	if !strings.Contains(a2.out, "from the shared cache directory") {
		t.Fatalf("org A run 2: tofu init did not use the shared cache\n%s", a2.out)
	}

	// Each org's objects sit under its own prefix and nowhere else.
	ctx := context.Background()
	for _, org := range []string{orgA, orgB} {
		keys, listErr := store.ListProviderCache(ctx, org, "")
		if listErr != nil || len(keys) < 1 {
			t.Fatalf("org %s cache listing = %v, %v; want at least one key", org, keys, listErr)
		}
	}
}
