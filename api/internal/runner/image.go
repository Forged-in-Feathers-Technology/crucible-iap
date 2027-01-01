// SPDX-License-Identifier: AGPL-3.0-or-later

package runner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/client"
)

const (
	// RunnerContractLabel is the image label that carries the runner contract
	// integer. The worker refuses a default runner image whose contract is
	// below MinRunnerContract. Later runner images must keep this name.
	RunnerContractLabel = "io.crucible.runner-contract"
	// MinRunnerContract is the lowest contract the worker accepts. Bump it
	// together with the LABEL in runner/Dockerfile when the worker needs a
	// newer entrypoint.
	MinRunnerContract = 2
	// ManagedPulumiContract is the first contract that can use Crucible-held
	// Pulumi state.
	ManagedPulumiContract = 3
	// PinnedCommitContract is the first contract that checks out an exact commit.
	PinnedCommitContract = 4
	// ReviewedApplyContract is the first contract in which Terragrunt, Ansible
	// and Pulumi record the planned commit, and destroys wait for confirmation.
	ReviewedApplyContract = 5

	// imageRefreshInterval is how long after a successful pull a mutable tag
	// is trusted before the next run re-checks the registry.
	imageRefreshInterval = 24 * time.Hour
	// pullFailureBackoff is the shortest wait before retrying a failed pull
	// when a local copy exists, so an air-gapped host does not wait on a
	// registry timeout every run.
	pullFailureBackoff = 15 * time.Minute
	// refreshPullTimeout bounds a refresh pull when a local copy exists. A
	// first-ever pull is not bounded.
	refreshPullTimeout = 10 * time.Minute
)

// imageAPI is the part of the Docker client the image policy needs. It is a
// seam for tests; *client.Client satisfies it.
type imageAPI interface {
	ImageInspect(ctx context.Context, imageID string, inspectOpts ...client.ImageInspectOption) (image.InspectResponse, error)
	ImagePull(ctx context.Context, refStr string, options image.PullOptions) (io.ReadCloser, error)
}

// isDigestRef reports whether ref pins the image by content digest.
func isDigestRef(ref string) bool { return strings.Contains(ref, "@sha256:") }

// contractOf returns the runner contract label of an image. The bool is false
// when the label is absent or not an integer.
func contractOf(info image.InspectResponse) (int, bool) {
	if info.Config == nil {
		return 0, false
	}
	raw, ok := info.Config.Labels[RunnerContractLabel]
	if !ok {
		return 0, false
	}
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return 0, false
	}
	return n, true
}

// contractTooOld returns the "too old" message for an image whose contract is
// missing or below MinRunnerContract, and false when the contract is fine.
func contractTooOld(img string, info image.InspectResponse, need int) (string, bool) {
	n, ok := contractOf(info)
	if ok && n >= need {
		return "", false
	}
	have := "none"
	if ok {
		have = strconv.Itoa(n)
	}
	return fmt.Sprintf("runner image too old (contract %s, need %d); pull %s", have, need, img), true
}

// imageLock returns the mutex that serialises pulls of one image, so
// concurrent runs and the startup refresh wait on a single pull.
func (r *Runner) imageLock(img string) *sync.Mutex {
	r.imgMu.Lock()
	defer r.imgMu.Unlock()
	if r.imgLocks == nil {
		r.imgLocks = map[string]*sync.Mutex{}
	}
	mu, ok := r.imgLocks[img]
	if !ok {
		mu = &sync.Mutex{}
		r.imgLocks[img] = mu
	}
	return mu
}

// pullState returns the last successful and the last failed pull time of img
// in this process (zero when none).
func (r *Runner) pullState(img string) (pulled, failed time.Time) {
	r.imgMu.Lock()
	defer r.imgMu.Unlock()
	return r.pulledAt[img], r.pullFailedAt[img]
}

func (r *Runner) recordPull(img string, ok bool) {
	r.imgMu.Lock()
	defer r.imgMu.Unlock()
	if r.pulledAt == nil {
		r.pulledAt = map[string]time.Time{}
	}
	if r.pullFailedAt == nil {
		r.pullFailedAt = map[string]time.Time{}
	}
	if ok {
		r.pulledAt[img] = r.now()
		delete(r.pullFailedAt, img)
		return
	}
	r.pullFailedAt[img] = r.now()
}

// pullDue reports whether a mutable tag that is present locally should be
// pulled now.
func (r *Runner) pullDue(img string) bool {
	pulled, failed := r.pullState(img)
	now := r.now()
	if !failed.IsZero() && now.Sub(failed) < pullFailureBackoff {
		return false
	}
	return pulled.IsZero() || now.Sub(pulled) >= imageRefreshInterval
}

// refreshImage makes sure img is usable locally, pulling it when the policy
// says so. It holds the per-image lock throughout. A failed pull with a local
// copy is a warning (the run continues on the local image); without a local
// copy it is an error.
func (r *Runner) refreshImage(ctx context.Context, img string, w io.Writer) error {
	mu := r.imageLock(img)
	mu.Lock()
	defer mu.Unlock()

	// Any inspect error means "no usable local copy"; not-found is not
	// distinguished on purpose (client.IsErrNotFound is deprecated).
	_, inspectErr := r.images.ImageInspect(ctx, img)
	present := inspectErr == nil
	if present && (isDigestRef(img) || !r.pullDue(img)) {
		return nil
	}

	pullCtx := ctx
	if present {
		var cancel context.CancelFunc
		pullCtx, cancel = context.WithTimeout(ctx, refreshPullTimeout)
		defer cancel()
	} else {
		logline(w, "image not found locally; pulling %s (first run may take a moment)", img)
	}

	err := r.pullImage(pullCtx, img)
	if err == nil {
		r.recordPull(img, true)
		logline(w, "pulled %s", img)
		return nil
	}
	if present {
		r.recordPull(img, false)
		slog.Warn("runner: image pull failed, using local image", "image", img, "err", err)
		logline(w, "warning: could not pull %s (%v); using the local copy", img, err)
		return nil
	}
	return fmt.Errorf("pull image %s: %w", img, err)
}

// pullImage pulls img and drains the progress stream.
func (r *Runner) pullImage(ctx context.Context, img string) error {
	rc, err := r.images.ImagePull(ctx, img, image.PullOptions{})
	if err != nil {
		return err
	}
	defer rc.Close()
	if _, err := io.Copy(io.Discard, rc); err != nil {
		return fmt.Errorf("pull stream: %w", err)
	}
	return nil
}

// startupRefresh pulls the configured default runner image in the background
// when the worker or agent starts, so `docker compose pull && up -d` is enough
// to upgrade the runner. It never blocks start, panics or exits the process; a
// run that arrives meanwhile waits on the same per-image lock.
func (r *Runner) startupRefresh(ctx context.Context, img string) {
	if img == "" {
		return
	}
	if err := r.refreshImage(ctx, img, io.Discard); err != nil {
		slog.Warn("runner: startup pull of the default runner image failed; the first run will retry",
			"image", img, "err", err)
		return
	}
	info, err := r.images.ImageInspect(ctx, img)
	if err != nil {
		slog.Warn("runner: could not inspect the default runner image", "image", img, "err", err)
		return
	}
	if msg, old := contractTooOld(img, info, MinRunnerContract); old {
		slog.Warn("runner: " + msg)
		return
	}
	slog.Info("runner: default runner image ready", "image", img)
}

// prepareImage refreshes img per policy and enforces the runner contract. The
// default image below MinRunnerContract fails the run; a custom per-stack image
// only gets a warning (the operator chose it). A job using Crucible-held Pulumi
// state, or pinned to a commit, needs that contract from any image.
func (r *Runner) prepareImage(ctx context.Context, img string, isDefault bool, required int, w io.Writer) error {
	if err := r.refreshImage(ctx, img, w); err != nil {
		return err
	}
	info, err := r.images.ImageInspect(ctx, img)
	if err != nil {
		return fmt.Errorf("inspect image %s: %w", img, err)
	}
	// What the job itself needs applies to custom images too.
	if required > 0 {
		if msg, old := contractTooOld(img, info, required); old {
			return errors.New(msg)
		}
	}
	msg, old := contractTooOld(img, info, MinRunnerContract)
	if !old {
		return nil
	}
	if isDefault {
		return errors.New(msg)
	}
	logline(w, "warning: custom runner image %s has no usable %s label at or above %d; it may lack current runner protections",
		img, RunnerContractLabel, MinRunnerContract)
	slog.Warn("runner: custom runner image below the runner contract", "image", img, "label", RunnerContractLabel, "min", MinRunnerContract)
	return nil
}

// requiredContract is the lowest contract that can run this job correctly.
func requiredContract(spec JobSpec) int {
	switch spec.Tool {
	case "terragrunt", "ansible", "pulumi":
		return ReviewedApplyContract
	}
	for _, entry := range spec.ExtraEnv {
		if strings.HasPrefix(entry, "CRUCIBLE_COMMIT_SHA=") {
			return PinnedCommitContract
		}
	}
	if spec.ManagedPulumi {
		return ManagedPulumiContract
	}
	return 0
}
