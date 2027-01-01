// SPDX-License-Identifier: AGPL-3.0-or-later
package runs

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/labstack/echo/v4"
)

// CommitEnvKey tells the runner which commit it must check out.
const CommitEnvKey = "CRUCIBLE_COMMIT_SHA"

var commitID = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

// ErrNoPlannedCommit stops an apply that would run whatever is on the branch now.
var ErrNoPlannedCommit = errors.New("no commit was recorded for this run's plan; start a new run")

// PinnedCommitEnv returns the environment entry that pins a run to a commit:
// the one that was planned, or for the plan of a pull request the one it was
// approved for. Terragrunt, Ansible and Pulumi read the repository again when
// applying, so they may not apply without one.
func PinnedCommitEnv(ctx context.Context, pool *pgxpool.Pool, runID, tool, phase string) ([]string, error) {
	var sha string
	err := pool.QueryRow(ctx, `
		SELECT COALESCE(planned_commit, CASE WHEN trigger = 'pull_request' THEN commit_sha END, '')
		FROM runs WHERE id = $1
	`, runID).Scan(&sha)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return nil, err
	}
	if sha != "" {
		return []string{CommitEnvKey + "=" + sha}, nil
	}
	replans := tool == "terragrunt" || tool == "ansible" || tool == "pulumi"
	if replans && strings.HasPrefix(phase, "apply") {
		return nil, ErrNoPlannedCommit
	}
	return nil, nil
}

// requirePlanPhase refuses plan output once the plan is over, so that what was
// reviewed cannot be replaced before or during the apply.
func (h *Handler) requirePlanPhase(c echo.Context, runID string) error {
	var planning bool
	if err := h.pool.QueryRow(c.Request().Context(),
		`SELECT status IN ('preparing', 'planning') FROM runs WHERE id = $1`, runID,
	).Scan(&planning); err != nil {
		return echo.NewHTTPError(http.StatusNotFound, "run not found")
	}
	if phase, _ := c.Get("phase").(string); phase == "apply" || !planning {
		return echo.NewHTTPError(http.StatusConflict, "the plan phase of this run is over")
	}
	return nil
}

// RecordCommit stores the commit a runner is about to plan. Only the first
// report counts: the runner sends it before any repository code runs, and that
// code holds the same token.
func (h *Handler) RecordCommit(c echo.Context) error {
	id := c.Param("id")
	if tokenRunID, _ := c.Get("runID").(string); tokenRunID != id {
		return echo.NewHTTPError(http.StatusForbidden, "token not valid for this run")
	}
	var req struct {
		SHA string `json:"sha"`
	}
	if err := c.Bind(&req); err != nil || !commitID.MatchString(req.SHA) {
		return echo.NewHTTPError(http.StatusBadRequest, "sha must be a full commit id")
	}
	if phase, _ := c.Get("phase").(string); phase != "apply" {
		if _, err := h.pool.Exec(c.Request().Context(), `
			UPDATE runs SET planned_commit = $2
			WHERE id = $1 AND planned_commit IS NULL AND status IN ('preparing', 'planning')
		`, id, req.SHA); err != nil {
			return echo.NewHTTPError(http.StatusInternalServerError, "failed to record commit")
		}
	}
	return c.NoContent(http.StatusNoContent)
}
