// SPDX-License-Identifier: AGPL-3.0-or-later
package webhooks

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/jackc/pgx/v5"
	"github.com/labstack/echo/v4"
	"github.com/ponack/crucible-iap/internal/queue"
)

// prSkipReason says why an event must not start anything on a stack, or "".
func prSkipReason(isPreview bool, mode string, event *webhookEvent) string {
	switch {
	case isPreview:
		// A preview stack tracks the pull request branch, so only the events of
		// its source stack may start runs on it.
		return "preview_stack"
	case event.prClosed || event.runType != "proposed":
		return ""
	case event.fromFork:
		return "fork_pull_request"
	case mode == "off":
		return "pr_runs_off"
	case mode != "auto" && event.commitSHA == "":
		return "no_commit" // an approval has to name a commit
	}
	return ""
}

// isFork compares the repositories a pull request moves between. A missing
// head repository means it was deleted, which only happens to forks.
func isFork(head, base string) bool { return base != "" && head != base }

// discardHeld drops runs of a pull request that are still waiting for approval.
func (h *Handler) discardHeld(ctx context.Context, stackID string, prNumber int) {
	_, _ = h.pool.Exec(ctx, `
		UPDATE runs SET status = 'discarded', finished_at = now()
		WHERE status = 'awaiting_approval' AND pr_number = $2
		  AND stack_id IN (SELECT id FROM stacks WHERE id = $1 OR preview_source_stack_id = $1)
	`, stackID, prNumber)
}

// previewDestroy decides how to tear down a preview: which commit to destroy
// with, and whether that needs approval. started is false when nothing ever ran
// on it, so there is nothing to destroy.
func (h *Handler) previewDestroy(ctx context.Context, previewStackID string) (commit string, started bool, err error) {
	if err = h.pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM runs WHERE stack_id = $1 AND started_at IS NOT NULL)
	`, previewStackID).Scan(&started); err != nil || !started {
		return "", started, err
	}
	err = h.pool.QueryRow(ctx, `
		SELECT commit_sha FROM runs
		WHERE stack_id = $1 AND trigger = 'pull_request' AND type = 'tracked'
		  AND started_at IS NOT NULL AND commit_sha IS NOT NULL
		ORDER BY started_at DESC LIMIT 1
	`, previewStackID).Scan(&commit)
	if errors.Is(err, pgx.ErrNoRows) {
		err = nil
	}
	return commit, true, err
}

var errEnqueue = errors.New("enqueue run")

// createEventRun records the run for a webhook event and starts it, unless it
// is held for approval (released by POST /runs/:id/approve).
func (h *Handler) createEventRun(ctx context.Context, event *webhookEvent, held bool,
	workerPoolID *string, job queue.RunJobArgs) (string, error) {
	status := "queued"
	if held {
		status = "awaiting_approval"
		h.discardHeld(ctx, job.StackID, event.prNumber)
	}
	if err := h.pool.QueryRow(ctx, `
		INSERT INTO runs (stack_id, worker_pool_id, status, type, trigger, commit_sha, commit_message, branch, pr_number, pr_url)
		VALUES ($1, $2, $10::run_status, $3::run_type, $4::run_trigger, $5, $6, $7, $8, $9)
		RETURNING id
	`, job.StackID, workerPoolID, event.runType, event.trigger,
		emptyToNil(event.commitSHA), emptyToNil(event.commitMessage), emptyToNil(event.branch),
		intToNil(event.prNumber), emptyToNil(event.prURL), status,
	).Scan(&job.RunID); err != nil {
		return "", fmt.Errorf("insert run: %w", err)
	}
	if held {
		return job.RunID, nil
	}
	if err := h.maybeEnqueueRun(ctx, workerPoolID, job); err != nil {
		return "", fmt.Errorf("%w: %w", errEnqueue, err)
	}
	return job.RunID, nil
}

// queuePreviewRun records the run that applies a preview stack, and starts it
// unless it is held for approval.
func (h *Handler) queuePreviewRun(ctx context.Context, previewStackID string, event *webhookEvent, apiURL string, held bool) error {
	job := queue.RunJobArgs{
		StackID:    previewStackID,
		RepoBranch: event.branch,
		RunType:    "tracked",
		AutoApply:  true,
		APIURL:     apiURL,
		VarOverrides: []string{
			fmt.Sprintf("PR_NUMBER=%d", event.prNumber),
			fmt.Sprintf("PR_BRANCH=%s", event.branch),
			fmt.Sprintf("PR_URL=%s", event.prURL),
		},
	}
	if err := h.pool.QueryRow(ctx, `
		SELECT tool, COALESCE(tool_version,''), repo_url, project_root, COALESCE(runner_image,'') FROM stacks WHERE id = $1
	`, previewStackID).Scan(&job.Tool, &job.ToolVersion, &job.RepoURL, &job.ProjectRoot, &job.RunnerImage); err != nil {
		return fmt.Errorf("reload preview stack: %w", err)
	}

	status := "queued"
	if held {
		status = "awaiting_approval"
		h.discardHeld(ctx, previewStackID, event.prNumber)
	}
	if err := h.pool.QueryRow(ctx, `
		INSERT INTO runs (stack_id, status, type, trigger, commit_sha, commit_message, branch, pr_number, pr_url, var_overrides)
		VALUES ($1, $7::run_status, 'tracked'::run_type, 'pull_request'::run_trigger, $2, $3, $4, $5, $6, $8)
		RETURNING id
	`, previewStackID,
		emptyToNil(event.commitSHA), emptyToNil(event.commitMessage), emptyToNil(event.branch),
		intToNil(event.prNumber), emptyToNil(event.prURL), status, job.VarOverrides,
	).Scan(&job.RunID); err != nil {
		return fmt.Errorf("insert preview run: %w", err)
	}
	if held {
		return nil
	}
	if _, err := h.q.EnqueueRun(ctx, job); err != nil {
		return fmt.Errorf("enqueue preview run: %w", err)
	}
	return nil
}

func derefString(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// parseStoredEvent re-reads a recorded delivery as an event that can start a run.
func parseStoredEvent(forge, eventType string, payload []byte) (*webhookEvent, error) {
	var event *webhookEvent
	var err error
	switch forge {
	case "github", "gitea", "gogs":
		event, err = parseGitHub(eventType, payload)
	case "gitlab":
		event, err = parseGitLab(eventType, payload)
	case "bitbucket":
		event, err = parseBitbucket(eventType, payload)
	case "azure_devops":
		event, err = parseAzureDevOps(payload)
	default:
		return nil, echo.NewHTTPError(http.StatusUnprocessableEntity, "unsupported forge")
	}
	if err != nil {
		return nil, echo.NewHTTPError(http.StatusUnprocessableEntity, "cannot parse original payload")
	}
	if event == nil || event.prClosed {
		return nil, echo.NewHTTPError(http.StatusUnprocessableEntity, "original event type cannot trigger a run")
	}
	return event, nil
}
