// SPDX-License-Identifier: AGPL-3.0-or-later
// Package agent provides the HTTP endpoints consumed by external worker-agent
// processes. Authentication is via a per-pool bearer token (not a user JWT).
package agent

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/labstack/echo/v4"
	"github.com/ponack/crucible-iap/internal/config"
	"github.com/ponack/crucible-iap/internal/envvars"
	"github.com/ponack/crucible-iap/internal/githubapp"
	"github.com/ponack/crucible-iap/internal/notify"
	"github.com/ponack/crucible-iap/internal/policy"
	"github.com/ponack/crucible-iap/internal/pulumistate"
	"github.com/ponack/crucible-iap/internal/queue"
	"github.com/ponack/crucible-iap/internal/runner"
	"github.com/ponack/crucible-iap/internal/runs"
	"github.com/ponack/crucible-iap/internal/secretstore"
	"github.com/ponack/crucible-iap/internal/settings"
	"github.com/ponack/crucible-iap/internal/storage"
	"github.com/ponack/crucible-iap/internal/vault"
	"github.com/ponack/crucible-iap/internal/varsets"
	"github.com/ponack/crucible-iap/internal/workerpools"
)

type Handler struct {
	pool      *pgxpool.Pool
	cfg       *config.Config
	vault     *vault.Vault
	storage   *storage.Client
	queue     *queue.Client
	finalizer *runs.Finalizer
}

func NewHandler(pool *pgxpool.Pool, cfg *config.Config, v *vault.Vault, s *storage.Client, q *queue.Client, n *notify.Notifier, e *policy.Engine) *Handler {
	return &Handler{
		pool:      pool,
		cfg:       cfg,
		vault:     v,
		storage:   s,
		queue:     q,
		finalizer: runs.NewFinalizer(pool, q, n, e),
	}
}

// PoolAuthMiddleware validates the Authorization: Bearer <token> header against
// the worker_pools table and sets "poolID" and "orgID" in the Echo context.
func (h *Handler) PoolAuthMiddleware(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		bearer := strings.TrimPrefix(c.Request().Header.Get("Authorization"), "Bearer ")
		if bearer == "" {
			return echo.NewHTTPError(http.StatusUnauthorized, "missing bearer token")
		}

		// We need the orgID to scope the pool lookup. The agent sends it as a header.
		orgID := c.Request().Header.Get("X-Org-ID")
		if orgID == "" {
			return echo.NewHTTPError(http.StatusUnauthorized, "missing X-Org-ID header")
		}

		poolID, err := workerpools.VerifyToken(c.Request().Context(), h.pool, orgID, bearer)
		if err != nil {
			return echo.NewHTTPError(http.StatusUnauthorized, "invalid pool token")
		}

		c.Set("poolID", poolID)
		c.Set("orgID", orgID)
		return next(c)
	}
}

// JobSpec is returned by Claim and contains everything the agent needs to execute the run.
type JobSpec struct {
	RunID       string   `json:"run_id"`
	StackID     string   `json:"stack_id"`
	Tool        string   `json:"tool"`
	RunnerImage string   `json:"runner_image"`
	RepoURL     string   `json:"repo_url"`
	RepoBranch  string   `json:"repo_branch"`
	ProjectRoot string   `json:"project_root"`
	RunType     string   `json:"run_type"` // tracked | proposed | destroy | apply
	AutoApply   bool     `json:"auto_apply"`
	VarOverrides []string `json:"var_overrides,omitempty"`
	Env         []string `json:"env,omitempty"` // decrypted KEY=value pairs
	VCSToken    string   `json:"vcs_token,omitempty"`
	JobToken    string   `json:"job_token"` // short-lived JWT for /internal callbacks
	APIURL      string   `json:"api_url"`
	// ManagedPulumi asks the agent to require a runner that can use it.
	ManagedPulumi bool `json:"managed_pulumi,omitempty"`
}

// Claim finds the oldest queued (or confirmed) run assigned to this pool and
// marks it as 'preparing'. Returns 204 when no work is available so the agent
// can back off and retry.
func (h *Handler) Claim(c echo.Context) error {
	poolID := c.Get("poolID").(string)
	orgID := c.Get("orgID").(string)
	ctx := c.Request().Context()

	apiURL := h.agentAPIURL(c)

	// Claim queued runs (initial plan/destroy phase) or confirmed runs (apply phase).
	// Use FOR UPDATE SKIP LOCKED so multiple agents in the same pool don't race.
	type claimRow struct {
		runID, stackID, runType, tool, runnerImage, repoURL, repoBranch, projectRoot string
		autoApply                                                                    bool
		varOverrides                                                                 []string
		status                                                                       string
	}

	var cr claimRow
	err := h.pool.QueryRow(ctx, `
		WITH next_run AS (
		    SELECT id, status FROM runs
		    WHERE worker_pool_id = $1 AND status IN ('queued', 'confirmed')
		      AND EXISTS (SELECT 1 FROM stacks s JOIN worker_pools p ON p.org_id = s.org_id
		                  WHERE s.id = runs.stack_id AND p.id = $1)
		    ORDER BY queued_at ASC
		    FOR UPDATE SKIP LOCKED
		    LIMIT 1
		)
		UPDATE runs AS r
		SET status = 'preparing', started_at = COALESCE(r.started_at, now())
		FROM next_run
		WHERE r.id = next_run.id
		RETURNING r.id, r.stack_id, r.type, next_run.status, r.var_overrides
	`, poolID).Scan(&cr.runID, &cr.stackID, &cr.runType, &cr.status, &cr.varOverrides)
	if err != nil {
		return c.NoContent(http.StatusNoContent) // nothing to do
	}

	// Determine effective run_type: confirmed means we're in the apply phase.
	runType := cr.runType
	if cr.status == "confirmed" {
		runType = "apply"
	}

	if err := h.pool.QueryRow(ctx, `
		SELECT tool, COALESCE(runner_image,''), repo_url, repo_branch, project_root, auto_apply
		FROM stacks WHERE id = $1
	`, cr.stackID).Scan(&cr.tool, &cr.runnerImage, &cr.repoURL, &cr.repoBranch, &cr.projectRoot, &cr.autoApply); err != nil {
		return fmt.Errorf("load stack: %w", err)
	}

	execType := runner.ExecutionRunType(cr.tool, runType, cr.runType)
	phase := runner.JobPhase(execType)
	vcsToken, env, sources := h.loadEnv(ctx, orgID, cr.stackID, cr.runID, apiURL)
	env = append(env, cr.varOverrides...)
	sources = append(sources, pulumistate.EnvSource{Env: cr.varOverrides})
	pin, err := runs.PinnedCommitEnv(ctx, h.pool, cr.runID, cr.tool, execType)
	if err != nil {
		h.refuse(ctx, orgID, cr.runID, err)
		return c.NoContent(http.StatusNoContent)
	}
	env = append(env, pin...)

	expires := jobExpiry(h.runnerJobTimeout(ctx))
	managed, err := h.authorizeBackend(ctx, cr.tool, pulumistate.Dispatch{
		StackID: cr.stackID, RunID: cr.runID, Phase: phase, Expires: expires,
	}, sources)
	if err != nil {
		h.refuse(ctx, orgID, cr.runID, err)
		return c.NoContent(http.StatusNoContent)
	}
	jobToken, err := h.issueJobToken(cr.runID, cr.stackID, phase, expires, managed)
	if err != nil {
		h.finishDispatch(ctx, cr.runID) // nothing was handed out
		return fmt.Errorf("issue job token: %w", err)
	}

	// Heartbeat the pool so last_seen_at stays fresh.
	_, _ = h.pool.Exec(ctx, `UPDATE worker_pools SET last_seen_at = now() WHERE id = $1`, poolID)

	// Filtered here because older agents pass the environment through as is.
	varOverrides := cr.varOverrides
	if managed {
		env, varOverrides = runner.ManagedPulumiEnv(env), runner.ManagedPulumiEnv(varOverrides)
	}

	return c.JSON(http.StatusOK, JobSpec{
		RunID:        cr.runID,
		StackID:      cr.stackID,
		Tool:         cr.tool,
		RunnerImage:  cr.runnerImage,
		RepoURL:      cr.repoURL,
		RepoBranch:   cr.repoBranch,
		ProjectRoot:  cr.projectRoot,
		RunType:      execType,
		AutoApply:    cr.autoApply,
		VarOverrides: varOverrides,
		Env:          env,
		VCSToken:     vcsToken,
		JobToken:     jobToken,
		APIURL:       apiURL,

		ManagedPulumi: managed,
	})
}

// AppendLog accepts a chunk of log text, broadcasts each line via PG NOTIFY
// (for live SSE subscribers) and appends the full chunk to MinIO.
func (h *Handler) AppendLog(c echo.Context) error {
	poolID := c.Get("poolID").(string)
	runID := c.Param("runID")
	ctx := c.Request().Context()

	// Verify this pool owns the run.
	var owns bool
	if err := h.pool.QueryRow(ctx, `
		SELECT EXISTS(SELECT 1 FROM runs WHERE id = $1 AND worker_pool_id = $2)
	`, runID, poolID).Scan(&owns); err != nil || !owns {
		return echo.ErrForbidden
	}

	chunk, err := io.ReadAll(io.LimitReader(c.Request().Body, 4<<20))
	if err != nil {
		return echo.ErrBadRequest
	}

	channel := "run_log_" + strings.ReplaceAll(runID, "-", "")
	scanner := bytes.NewBuffer(chunk)
	for {
		line, err := scanner.ReadString('\n')
		if line != "" {
			payload := strings.TrimRight(line, "\n")
			if len(payload) > 7900 {
				payload = payload[:7900] + "...[truncated]"
			}
			_, _ = h.pool.Exec(ctx, "SELECT pg_notify($1, $2)", channel, payload)
		}
		if err != nil {
			break
		}
	}

	if err := h.storage.PutLog(ctx, runID, chunk); err != nil {
		slog.Warn("agent: failed to persist log chunk", "run_id", runID, "err", err)
	}

	return c.NoContent(http.StatusNoContent)
}

// Finish signals that the agent has completed executing a run. The server
// drives all post-execution state transitions (policy eval, auto-apply, etc.).
func (h *Handler) Finish(c echo.Context) error {
	poolID := c.Get("poolID").(string)
	runID := c.Param("runID")
	ctx := c.Request().Context()

	var req struct {
		Success          bool   `json:"success"`
		ErrorMsg         string `json:"error,omitempty"`
		ContainerStopped bool   `json:"container_stopped,omitempty"`
		JobToken         string `json:"job_token,omitempty"`
	}
	if err := c.Bind(&req); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	released := req.ContainerStopped && h.confirmStopped(ctx, poolID, runID, req.JobToken)

	// Verify the run belongs to this pool and is still executing.
	var stackID, orgID, runType string
	var autoApply bool
	var varOverrides []string
	var runnerImage, repoURL, repoBranch, projectRoot, tool, toolVersion string
	if err := h.pool.QueryRow(ctx, `
		SELECT r.stack_id, s.org_id, r.type, s.auto_apply, r.var_overrides,
		       s.tool, COALESCE(s.tool_version,''), COALESCE(s.runner_image,''), s.repo_url, s.repo_branch, s.project_root
		FROM runs r JOIN stacks s ON s.id = r.stack_id
		WHERE r.id = $1 AND r.worker_pool_id = $2
		  AND r.status IN ('preparing', 'planning', 'applying')
	`, runID, poolID).Scan(&stackID, &orgID, &runType, &autoApply, &varOverrides,
		&tool, &toolVersion, &runnerImage, &repoURL, &repoBranch, &projectRoot); err != nil {
		if released { // a late report for a run that already ended
			return c.NoContent(http.StatusNoContent)
		}
		return echo.NewHTTPError(http.StatusNotFound, "run not found or not executing")
	}

	// Determine effective run type — if run.status was 'confirmed' before claim, it's apply.
	// We can detect this by checking if the run was previously confirmed.
	effectiveRunType := runType
	var confirmedAt *time.Time
	_ = h.pool.QueryRow(ctx, `SELECT approved_at FROM runs WHERE id = $1`, runID).Scan(&confirmedAt)
	if confirmedAt != nil && (runType == "tracked" || runType == "destroy") {
		effectiveRunType = "apply"
	}

	// Emit [DONE] so live SSE subscribers close.
	channel := "run_log_" + strings.ReplaceAll(runID, "-", "")
	_, _ = h.pool.Exec(context.Background(), "SELECT pg_notify($1, $2)", channel, "[DONE]")

	apiURL := h.agentAPIURL(c)
	args := queue.RunJobArgs{
		RunID: runID, StackID: stackID,
		Tool: tool, ToolVersion: toolVersion, RunnerImage: runnerImage,
		RepoURL: repoURL, RepoBranch: repoBranch, ProjectRoot: projectRoot,
		RunType: effectiveRunType, AutoApply: autoApply, APIURL: apiURL,
		VarOverrides: varOverrides,
	}

	if !req.Success {
		cause := fmt.Errorf("%s", req.ErrorMsg)
		if req.ErrorMsg == "" {
			cause = fmt.Errorf("run failed (agent reported failure)")
		}
		_ = h.finalizer.Fail(ctx, orgID, runID, cause)
		return c.NoContent(http.StatusNoContent)
	}

	_ = h.finalizer.Complete(ctx, slog.Default(), orgID, args)
	return c.NoContent(http.StatusNoContent)
}

func (h *Handler) loadEnv(ctx context.Context, orgID, stackID, runID, apiURL string) (vcsToken string, env []string, sources []pulumistate.EnvSource) {
	log := slog.With("run_id", runID)
	vcsToken, err := secretstore.LoadVCSToken(ctx, h.pool, h.vault, stackID)
	if err != nil {
		log.Warn("agent: failed to load VCS token", "err", err)
	}
	if tok, err := githubapp.CloneToken(ctx, h.pool, h.vault, stackID); err != nil {
		log.Warn("agent: failed to mint GitHub App clone token; using PAT if any", "err", err)
	} else if tok != "" {
		vcsToken = tok
	}
	storeEnv, err := secretstore.LoadForStack(ctx, h.pool, h.vault, stackID)
	if err != nil {
		log.Warn("agent: failed to load external secret store", "err", err)
	}
	sources = append(sources, pulumistate.EnvSource{Env: storeEnv, Err: err})
	varSetEnv, err := varsets.LoadForStack(ctx, h.pool, h.vault, stackID)
	if err != nil {
		log.Warn("agent: failed to load variable sets", "err", err)
	}
	sources = append(sources, pulumistate.EnvSource{Env: varSetEnv, Err: err})
	builtinEnv, err := envvars.LoadForStack(ctx, h.pool, h.vault, stackID)
	if err != nil {
		log.Warn("agent: failed to load stack env vars", "err", err)
	}
	sources = append(sources, pulumistate.EnvSource{Env: builtinEnv, Err: err})
	return vcsToken, append(append(storeEnv, varSetEnv...), builtinEnv...), sources
}

func (h *Handler) runnerJobTimeout(ctx context.Context) int {
	sysSettings, err := settings.Load(ctx, h.pool, h.cfg)
	if err != nil {
		slog.Warn("agent: failed to load system settings, using configured job timeout", "err", err)
		return h.cfg.RunnerJobTimeoutMinutes
	}
	return sysSettings.RunnerJobTimeoutMins
}

// jobExpiry is when the job credential lapses, at the precision a token keeps.
func jobExpiry(timeoutMins int) time.Time {
	return time.Now().Add(time.Duration(timeoutMins+5) * time.Minute).Truncate(time.Second)
}

func (h *Handler) authorizeBackend(ctx context.Context, tool string, d pulumistate.Dispatch,
	sources []pulumistate.EnvSource) (bool, error) {
	if tool != "pulumi" {
		return false, nil
	}
	selection, err := pulumistate.Select(sources...)
	if err != nil {
		return false, err
	}
	d.Selection = selection
	return pulumistate.PrepareDispatch(ctx, h.pool, d)
}

// refuse ends a claimed run that may not start, so it is not stranded in
// preparing, and leaves the reason in its log.
func (h *Handler) refuse(ctx context.Context, orgID, runID string, cause error) {
	if h.storage != nil {
		if err := h.storage.PutLog(ctx, runID, []byte("[crucible] run not started: "+cause.Error()+"\n")); err != nil {
			slog.Warn("agent: failed to persist run log", "run_id", runID, "err", err)
		}
	}
	if err := pulumistate.MarkRefused(ctx, h.pool, runID); err != nil {
		slog.Warn("agent: failed to mark the refused run", "run_id", runID, "err", err)
	}
	_ = h.finalizer.Fail(ctx, orgID, runID, cause) // returns cause once recorded
	_, _ = h.pool.Exec(ctx, "SELECT pg_notify($1, $2)", "run_log_"+strings.ReplaceAll(runID, "-", ""), "[DONE]")
}

func (h *Handler) finishDispatch(ctx context.Context, runID string) {
	if err := pulumistate.FinishDispatch(ctx, h.pool, runID); err != nil {
		slog.Warn("agent: failed to release the Pulumi apply reservation", "run_id", runID, "err", err)
	}
}

// confirmStopped releases an external apply's reservation when the pool that
// ran it reports, with the job's own credential, that the container stopped.
// The credential may have expired, or the run been canceled, by then.
func (h *Handler) confirmStopped(ctx context.Context, poolID, runID, raw string) bool {
	claims := jwt.MapClaims{}
	_, err := jwt.NewParser(jwt.WithValidMethods([]string{"HS256"}), jwt.WithoutClaimsValidation()).
		ParseWithClaims(raw, claims, func(*jwt.Token) (any, error) { return []byte(h.cfg.SecretKey), nil })
	if err != nil {
		return false
	}
	exp, err := claims.GetExpirationTime()
	aud, audErr := claims.GetAudience()
	if err != nil || exp == nil || audErr != nil || !slices.Contains(aud, "runner") ||
		claims["run_id"] != runID || claims["phase"] != "apply" {
		return false
	}
	stackID, _ := claims["stack_id"].(string)
	tag, err := h.pool.Exec(ctx, `
		UPDATE runs SET pulumi_dispatch_finished_at = clock_timestamp()
		WHERE id = $1 AND stack_id::text = $2 AND worker_pool_id = $3 AND pulumi_dispatch_finished_at IS NULL
		  AND pulumi_dispatch_expires_at = to_timestamp($4)
	`, runID, stackID, poolID, exp.Unix())
	if err != nil {
		slog.Warn("agent: failed to record the stop report", "run_id", runID, "err", err)
		return false
	}
	return tag.RowsAffected() == 1
}

func (h *Handler) issueJobToken(runID, stackID, phase string, expires time.Time, managed bool) (string, error) {
	now := time.Now()
	claims := jwt.MapClaims{
		"run_id":   runID,
		"stack_id": stackID,
		"iss":      "crucible",
		"aud":      []string{"runner"},
		"phase":    phase,
		"iat":      now.Unix(),
		"exp":      expires.Unix(),
	}
	if managed {
		claims["pulumi_managed"] = true
	}
	return jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(h.cfg.SecretKey))
}

func (h *Handler) agentAPIURL(c echo.Context) string {
	if u := h.cfg.RunnerAPIURL; u != "" {
		return u
	}
	return c.Scheme() + "://" + c.Request().Host
}
