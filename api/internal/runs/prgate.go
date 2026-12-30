// SPDX-License-Identifier: AGPL-3.0-or-later
package runs

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/labstack/echo/v4"
	"github.com/ponack/crucible-iap/internal/access"
	"github.com/ponack/crucible-iap/internal/audit"
	"github.com/ponack/crucible-iap/internal/queue"
)

// CommitEnvKey tells the runner which commit it must check out.
const CommitEnvKey = "CRUCIBLE_COMMIT_SHA"

// PinnedCommitEnv returns the environment entry that pins a pull request run to
// the commit it was created for, so a later push cannot change what was
// approved. Other runs return nothing.
func PinnedCommitEnv(ctx context.Context, pool *pgxpool.Pool, runID string) ([]string, error) {
	var sha string
	err := pool.QueryRow(ctx, `
		SELECT COALESCE(commit_sha,'') FROM runs WHERE id = $1 AND trigger = 'pull_request'
	`, runID).Scan(&sha)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && sha == "") {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return []string{CommitEnvKey + "=" + sha}, nil
}

type heldRun struct {
	job          queue.RunJobArgs
	workerPoolID *string
}

// loadHeld builds the job for a held run. A preview stack's runs also require
// write access to the stack it previews, whose members may be restricted.
func (h *Handler) loadHeld(c echo.Context, runID, orgID string) (heldRun, error) {
	ctx := c.Request().Context()
	var r heldRun
	var runBranch string
	var sourceStackID *string
	var isLocked, isDisabled, isPreview bool
	var lockReason *string
	j := &r.job
	err := h.pool.QueryRow(ctx, `
		SELECT r.id, r.stack_id, r.type, COALESCE(r.branch,''), r.var_overrides, r.worker_pool_id,
		       s.tool, COALESCE(s.tool_version,''), COALESCE(s.runner_image,''), s.repo_url, s.repo_branch,
		       s.project_root, s.is_locked, s.lock_reason, s.is_disabled, s.is_preview, s.preview_source_stack_id
		FROM runs r JOIN stacks s ON s.id = r.stack_id
		WHERE r.id = $1 AND s.org_id = $2
	`, runID, orgID).Scan(&j.RunID, &j.StackID, &j.RunType, &runBranch, &j.VarOverrides, &r.workerPoolID,
		&j.Tool, &j.ToolVersion, &j.RunnerImage, &j.RepoURL, &j.RepoBranch,
		&j.ProjectRoot, &isLocked, &lockReason, &isDisabled, &isPreview, &sourceStackID)
	if err != nil {
		return r, echo.NewHTTPError(http.StatusNotFound, "run not found")
	}
	if sourceStackID != nil {
		userID, _ := c.Get("userID").(string)
		if err := requireStackWriteAccess(c, h.pool, *sourceStackID, userID, orgID); err != nil {
			return r, err
		}
	}
	if isDisabled {
		return r, echo.NewHTTPError(http.StatusConflict, "stack is disabled")
	}
	if err := lockedError(isLocked, lockReason); err != nil {
		return r, err
	}
	// A proposed run plans the pull request branch; preview stacks already track it.
	if j.RunType == "proposed" && runBranch != "" {
		j.RepoBranch = runBranch
	}
	j.AutoApply = isPreview && j.RunType == "tracked"
	j.APIURL = h.runnerAPIURL(c)
	return r, nil
}

// releaseHeld lets an awaiting_approval run start. The caller has already
// checked write access to the run's stack.
func (h *Handler) releaseHeld(c echo.Context, runID string) error {
	ctx := c.Request().Context()
	userID, _ := c.Get("userID").(string)
	orgID := c.Get("orgID").(string)

	r, err := h.loadHeld(c, runID, orgID)
	if err != nil {
		return err
	}
	if err := checkRunQuota(c, h.pool, orgID); err != nil {
		return err
	}
	// queued_at restarts so that approval expiry does not count the time held.
	tag, err := h.pool.Exec(ctx, `
		UPDATE runs SET status = 'queued', queued_at = now() WHERE id = $1 AND status = 'awaiting_approval'
	`, runID)
	if err != nil || tag.RowsAffected() == 0 {
		return echo.NewHTTPError(http.StatusConflict, "run cannot be approved in its current state")
	}
	if r.workerPoolID == nil { // pool runs are claimed by an agent
		if _, err := h.queue.EnqueueRun(ctx, r.job); err != nil {
			slog.Error("enqueue approved pull request run", "run_id", runID, "err", err)
			_, _ = h.pool.Exec(ctx, `UPDATE runs SET status = 'awaiting_approval' WHERE id = $1 AND status = 'queued'`, runID)
			return echo.NewHTTPError(http.StatusInternalServerError, "failed to enqueue run")
		}
	}
	audit.Record(ctx, h.pool, audit.Event{
		ActorID: userID, Action: "run.pr_approved", ResourceID: runID, ResourceType: "run", OrgID: orgID,
	})
	return c.NoContent(http.StatusNoContent)
}

// requireRunWriteAccess is requireStackWriteAccess for the stack of a run.
func (h *Handler) requireRunWriteAccess(c echo.Context, runID string) error {
	if saRole, ok := c.Get("saRole").(string); ok && saRole != "" {
		return nil
	}
	userID, _ := c.Get("userID").(string)
	role, err := access.StackRoleForRun(c.Request().Context(), h.pool, runID, userID, c.Get("orgID").(string))
	if err != nil || role == "" || role == "viewer" {
		return echo.NewHTTPError(http.StatusForbidden, "insufficient permissions for this stack")
	}
	return nil
}
