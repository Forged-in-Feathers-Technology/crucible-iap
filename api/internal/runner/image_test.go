// SPDX-License-Identifier: AGPL-3.0-or-later

package runner

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/client"
)

const (
	testTag    = "registry.example.test/runner:latest"
	testCustom = "registry.example.test/custom:1"
	testDigest = "registry.example.test/runner@sha256:0000000000000000000000000000000000000000000000000000000000000000"
)

// fakeImages is an imageAPI with scripted local images and pull results.
type fakeImages struct {
	mu        sync.Mutex
	local     map[string]map[string]string // ref -> labels (nil map = image without labels)
	pullLabel map[string]map[string]string // labels the local copy gets after a successful pull
	pullErr   map[string]error
	pulls     map[string]int
	hold      chan struct{} // when set, ImagePull blocks until it is closed
	entered   chan struct{} // receives once per ImagePull entry when set
}

func newFake() *fakeImages {
	return &fakeImages{
		local:     map[string]map[string]string{},
		pullLabel: map[string]map[string]string{},
		pullErr:   map[string]error{},
		pulls:     map[string]int{},
	}
}

func inspectResp(labels map[string]string) image.InspectResponse {
	var resp image.InspectResponse
	b, _ := json.Marshal(map[string]any{"Config": map[string]any{"Labels": labels}})
	if err := json.Unmarshal(b, &resp); err != nil {
		panic(err)
	}
	return resp
}

func (f *fakeImages) ImageInspect(_ context.Context, ref string, _ ...client.ImageInspectOption) (image.InspectResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	labels, ok := f.local[ref]
	if !ok {
		return image.InspectResponse{}, errors.New("no such image")
	}
	return inspectResp(labels), nil
}

func (f *fakeImages) ImagePull(_ context.Context, ref string, _ image.PullOptions) (io.ReadCloser, error) {
	f.mu.Lock()
	hold, entered := f.hold, f.entered
	f.mu.Unlock()
	if entered != nil {
		entered <- struct{}{}
	}
	if hold != nil {
		<-hold
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pulls[ref]++
	if err := f.pullErr[ref]; err != nil {
		return nil, err
	}
	if labels, ok := f.pullLabel[ref]; ok {
		f.local[ref] = labels
	} else if _, have := f.local[ref]; !have {
		f.local[ref] = map[string]string{RunnerContractLabel: "2"}
	}
	return io.NopCloser(strings.NewReader("")), nil
}

func (f *fakeImages) pullCount(ref string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pulls[ref]
}

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

func newTestRunner(t *testing.T, f *fakeImages) (*Runner, *fakeClock) {
	t.Helper()
	clk := &fakeClock{t: time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)}
	return &Runner{images: f, now: clk.Now}, clk
}

func contract(n string) map[string]string { return map[string]string{RunnerContractLabel: n} }

func prepare(t *testing.T, r *Runner, img string, isDefault bool) (string, error) {
	t.Helper()
	var buf bytes.Buffer
	err := r.prepareImage(context.Background(), img, isDefault, 0, &buf)
	return buf.String(), err
}

func mustPrepare(t *testing.T, r *Runner, img string, isDefault bool) string {
	t.Helper()
	log, err := prepare(t, r, img, isDefault)
	if err != nil {
		t.Fatalf("prepareImage(%s) = %v, want nil", img, err)
	}
	return log
}

func wantPulls(t *testing.T, f *fakeImages, ref string, want int) {
	t.Helper()
	if got := f.pullCount(ref); got != want {
		t.Errorf("pulls of %s = %d, want %d", ref, got, want)
	}
}

func TestPrepareImage_CustomFirstUsePulls(t *testing.T) {
	f := newFake()
	f.local[testCustom] = contract("2") // stale local copy of a custom image
	r, _ := newTestRunner(t, f)
	mustPrepare(t, r, testCustom, false)
	wantPulls(t, f, testCustom, 1)
	mustPrepare(t, r, testCustom, false)
	wantPulls(t, f, testCustom, 1)
}

func TestPrepareImage_NoPullWithin24h(t *testing.T) {
	f := newFake()
	f.local[testTag] = contract("2")
	r, clk := newTestRunner(t, f)
	mustPrepare(t, r, testTag, true)
	clk.Advance(23*time.Hour + 59*time.Minute)
	mustPrepare(t, r, testTag, true)
	wantPulls(t, f, testTag, 1)
}

func TestPrepareImage_PullsAfter24h(t *testing.T) {
	f := newFake()
	f.local[testTag] = contract("2")
	r, clk := newTestRunner(t, f)
	mustPrepare(t, r, testTag, true)
	clk.Advance(24 * time.Hour)
	mustPrepare(t, r, testTag, true)
	wantPulls(t, f, testTag, 2)
}

func TestPrepareImage_DigestNeverPulledWhenPresent(t *testing.T) {
	f := newFake()
	f.local[testDigest] = contract("2")
	r, clk := newTestRunner(t, f)
	mustPrepare(t, r, testDigest, false)
	clk.Advance(72 * time.Hour)
	mustPrepare(t, r, testDigest, false)
	wantPulls(t, f, testDigest, 0)
}

func TestPrepareImage_DigestPulledWhenAbsent(t *testing.T) {
	f := newFake()
	r, _ := newTestRunner(t, f)
	mustPrepare(t, r, testDigest, false)
	wantPulls(t, f, testDigest, 1)
}

func TestPrepareImage_PullFailureWithLocalContinues(t *testing.T) {
	f := newFake()
	f.local[testTag] = contract("2")
	f.pullErr[testTag] = errors.New("registry unreachable")
	r, _ := newTestRunner(t, f)
	log := mustPrepare(t, r, testTag, true)
	if !strings.Contains(log, "warning: could not pull "+testTag) || !strings.Contains(log, "using the local copy") {
		t.Errorf("run log lacks the pull warning:\n%s", log)
	}
}

func TestPrepareImage_PullFailureBacksOff(t *testing.T) {
	f := newFake()
	f.local[testTag] = contract("2")
	f.pullErr[testTag] = errors.New("registry unreachable")
	r, clk := newTestRunner(t, f)
	mustPrepare(t, r, testTag, true)
	clk.Advance(14 * time.Minute)
	mustPrepare(t, r, testTag, true)
	wantPulls(t, f, testTag, 1)
	clk.Advance(time.Minute)
	mustPrepare(t, r, testTag, true)
	wantPulls(t, f, testTag, 2)
}

func TestPrepareImage_PullFailureWithoutLocalFails(t *testing.T) {
	f := newFake()
	f.pullErr[testTag] = errors.New("registry unreachable")
	r, _ := newTestRunner(t, f)
	_, err := prepare(t, r, testTag, true)
	if err == nil || !strings.Contains(err.Error(), "pull image "+testTag) || !strings.Contains(err.Error(), "registry unreachable") {
		t.Fatalf("err = %v, want the pull error", err)
	}
}

func TestPrepareImage_DefaultMissingLabelFails(t *testing.T) {
	f := newFake()
	f.local[testTag] = nil
	r, _ := newTestRunner(t, f)
	_, err := prepare(t, r, testTag, true)
	want := "runner image too old (contract none, need 2); pull " + testTag
	if err == nil || err.Error() != want {
		t.Fatalf("err = %v, want %q", err, want)
	}
}

func TestPrepareImage_DefaultLowLabelFails(t *testing.T) {
	f := newFake()
	f.local[testTag] = contract("1")
	r, _ := newTestRunner(t, f)
	_, err := prepare(t, r, testTag, true)
	want := "runner image too old (contract 1, need 2); pull " + testTag
	if err == nil || err.Error() != want {
		t.Fatalf("err = %v, want %q", err, want)
	}
}

func TestPrepareImage_DefaultNonIntegerLabelFails(t *testing.T) {
	f := newFake()
	f.local[testTag] = contract("two")
	r, _ := newTestRunner(t, f)
	_, err := prepare(t, r, testTag, true)
	if err == nil || !strings.HasPrefix(err.Error(), "runner image too old (contract none, need 2)") {
		t.Fatalf("err = %v, want a too-old error", err)
	}
}

func TestPrepareImage_CustomMissingLabelWarns(t *testing.T) {
	f := newFake()
	f.local[testCustom] = nil
	r, _ := newTestRunner(t, f)
	log := mustPrepare(t, r, testCustom, false)
	if !strings.Contains(log, "warning: custom runner image "+testCustom) || !strings.Contains(log, RunnerContractLabel) {
		t.Errorf("run log lacks the custom-image warning:\n%s", log)
	}
}

func TestPrepareImage_ContractOKPasses(t *testing.T) {
	f := newFake()
	f.local[testTag] = contract("3")
	r, _ := newTestRunner(t, f)
	log := mustPrepare(t, r, testTag, true)
	if strings.Contains(log, "warning") {
		t.Errorf("unexpected warning:\n%s", log)
	}
}

func TestPrepareImage_ConcurrentRunsPullOnce(t *testing.T) {
	f := newFake()
	f.local[testTag] = contract("2")
	r, _ := newTestRunner(t, f)
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var buf bytes.Buffer
			if err := r.prepareImage(context.Background(), testTag, true, 0, &buf); err != nil {
				t.Errorf("prepareImage: %v", err)
			}
		}()
	}
	wg.Wait()
	wantPulls(t, f, testTag, 1)
}

func TestStartupRefresh_PullsDefaultImage(t *testing.T) {
	f := newFake()
	f.local[testTag] = nil // stale, no label
	f.pullLabel[testTag] = contract("2")
	r, _ := newTestRunner(t, f)
	r.startupRefresh(context.Background(), testTag)
	wantPulls(t, f, testTag, 1)
	mustPrepare(t, r, testTag, true)
	wantPulls(t, f, testTag, 1)
}

func TestStartupRefresh_RunDuringStartupPullWaits(t *testing.T) {
	f := newFake()
	f.local[testTag] = nil
	f.pullLabel[testTag] = contract("2")
	f.hold = make(chan struct{})
	f.entered = make(chan struct{}, 4)
	r, _ := newTestRunner(t, f)

	done := make(chan struct{})
	go func() {
		defer close(done)
		r.startupRefresh(context.Background(), testTag)
	}()
	<-f.entered // the startup pull is in flight

	runErr := make(chan error, 1)
	go func() {
		var buf bytes.Buffer
		runErr <- r.prepareImage(context.Background(), testTag, true, 0, &buf)
	}()
	select {
	case err := <-runErr:
		t.Fatalf("run finished while the startup pull was in flight: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	close(f.hold)
	if err := <-runErr; err != nil {
		t.Fatalf("run after startup pull: %v", err)
	}
	<-done
	wantPulls(t, f, testTag, 1)
}

func TestStartupRefresh_FailureWithLocalCopyWarns(t *testing.T) {
	f := newFake()
	f.local[testTag] = contract("2")
	f.pullErr[testTag] = errors.New("registry unreachable")
	r, clk := newTestRunner(t, f)
	r.startupRefresh(context.Background(), testTag)
	wantPulls(t, f, testTag, 1)
	clk.Advance(5 * time.Minute)
	mustPrepare(t, r, testTag, true)
	wantPulls(t, f, testTag, 1) // inside the 15 min back-off
}

func TestStartupRefresh_FailureWithoutLocalCopyFirstRunRetries(t *testing.T) {
	f := newFake()
	f.pullErr[testTag] = errors.New("registry unreachable")
	r, _ := newTestRunner(t, f)
	r.startupRefresh(context.Background(), testTag)
	wantPulls(t, f, testTag, 1)
	delete(f.pullErr, testTag) // registry is back
	mustPrepare(t, r, testTag, true)
	wantPulls(t, f, testTag, 2)
}

func TestStartupRefresh_DigestPresentNotPulled(t *testing.T) {
	f := newFake()
	f.local[testDigest] = contract("2")
	r, _ := newTestRunner(t, f)
	r.startupRefresh(context.Background(), testDigest)
	wantPulls(t, f, testDigest, 0)
}

func TestStartupRefresh_EmptyImageNoop(t *testing.T) {
	f := newFake()
	r, _ := newTestRunner(t, f)
	r.startupRefresh(context.Background(), "")
	if len(f.pulls) != 0 {
		t.Errorf("pulls = %v, want none", f.pulls)
	}
}

// realDocker returns a Docker client, the throwaway-registry ref and the OLD
// and NEW source images, or skips when the env vars are not set.
func realDocker(t *testing.T) (docker *client.Client, ref, oldImg, newImg string) {
	t.Helper()
	registry := os.Getenv("CRUCIBLE_IT_REGISTRY")
	oldImg = os.Getenv("CRUCIBLE_IT_OLD_IMAGE")
	newImg = os.Getenv("CRUCIBLE_IT_NEW_IMAGE")
	if registry == "" || oldImg == "" || newImg == "" {
		t.Skip("CRUCIBLE_IT_REGISTRY, CRUCIBLE_IT_OLD_IMAGE and CRUCIBLE_IT_NEW_IMAGE not set")
	}
	docker, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		t.Fatalf("docker client: %v", err)
	}
	ref = registry + "/crucible-runner-it:latest"
	t.Cleanup(func() { _, _ = docker.ImageRemove(context.Background(), ref, image.RemoveOptions{Force: true}) })
	return docker, ref, oldImg, newImg
}

// pushAs tags src as ref and pushes it to the throwaway registry.
func pushAs(t *testing.T, docker *client.Client, src, ref string) {
	t.Helper()
	ctx := context.Background()
	if err := docker.ImageTag(ctx, src, ref); err != nil {
		t.Fatalf("tag %s: %v", src, err)
	}
	auth := base64.URLEncoding.EncodeToString([]byte("{}"))
	rc, err := docker.ImagePush(ctx, ref, image.PushOptions{RegistryAuth: auth})
	if err != nil {
		t.Fatalf("push %s: %v", ref, err)
	}
	defer rc.Close()
	out, err := io.ReadAll(rc)
	if err != nil || bytes.Contains(out, []byte(`"errorDetail"`)) {
		t.Fatalf("push %s failed: %v %s", ref, err, out)
	}
}

func wantTooOld(t *testing.T, err error, ref, why string) {
	t.Helper()
	want := "runner image too old (contract none, need 2); pull " + ref
	if err == nil || err.Error() != want {
		t.Fatalf("%s: err = %v, want %q", why, err, want)
	}
}

// TestPrepareImage_RealDockerUpgrade proves the upgrade path against a real
// Docker daemon and a throwaway registry (see the refresh-e2e.sh helper).
// Skipped unless CRUCIBLE_IT_REGISTRY, CRUCIBLE_IT_OLD_IMAGE and
// CRUCIBLE_IT_NEW_IMAGE are set.
func TestPrepareImage_RealDockerUpgrade(t *testing.T) {
	docker, ref, oldImg, newImg := realDocker(t)
	ctx := context.Background()
	fresh := func() *Runner { return &Runner{images: docker, now: time.Now} }

	// 1. The registry holds the OLD (unlabelled) image: a fresh runner refuses it.
	pushAs(t, docker, oldImg, ref)
	_, err := prepare(t, fresh(), ref, true)
	wantTooOld(t, err, ref, "old image")

	// 2. Publish NEW, then make the host cache stale again (an upgraded install).
	pushAs(t, docker, newImg, ref)
	if err := docker.ImageTag(ctx, oldImg, ref); err != nil {
		t.Fatalf("re-tag old: %v", err)
	}

	// 3. Within 24h of a pull in this process, the stale copy is still used.
	r := fresh()
	r.recordPull(ref, true)
	_, err = prepare(t, r, ref, true)
	wantTooOld(t, err, ref, "stale copy within 24h (no pull)")

	// 4. A restarted worker (fresh process state) pulls at start.
	r = fresh()
	r.startupRefresh(ctx, ref)
	mustPrepare(t, r, ref, true)
	info, err := docker.ImageInspect(ctx, ref)
	if err != nil {
		t.Fatalf("inspect: %v", err)
	}
	if n, ok := contractOf(info); !ok || n != 2 {
		t.Fatalf("contract after refresh = %d (ok=%v), want 2", n, ok)
	}
}

func TestRequiredContract_PinnedCommit(t *testing.T) {
	spec := JobSpec{ManagedPulumi: true, ExtraEnv: []string{"CRUCIBLE_COMMIT_SHA=abc1234"}}
	if got := requiredContract(spec); got != PinnedCommitContract {
		t.Fatalf("pinned run requires %d, want %d", got, PinnedCommitContract)
	}
	if got := requiredContract(JobSpec{}); got != 0 {
		t.Fatalf("plain run requires %d, want 0", got)
	}
}

func TestRequiredContract_ToolsThatNeedACommitRecorded(t *testing.T) {
	for _, tool := range []string{"terragrunt", "ansible", "pulumi"} {
		if got := requiredContract(JobSpec{Tool: tool}); got != ReviewedApplyContract {
			t.Errorf("%s requires %d, want %d", tool, got, ReviewedApplyContract)
		}
	}
	for _, tool := range []string{"terragrunt", "ansible", "pulumi"} {
		if got := ExecutionRunType(tool, "apply", "destroy"); got != "apply-destroy" {
			t.Errorf("confirmed %s destroy runs as %q", tool, got)
		}
	}
}
