// SPDX-License-Identifier: AGPL-3.0-or-later
// Internal callbacks called by ephemeral runner containers during a job.
package runs

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"path"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/labstack/echo/v4"
	"github.com/ponack/crucible-iap/internal/audit"
	"github.com/ponack/crucible-iap/internal/storage"
)

// RunStatus exposes only the current status to the job credential for this run.
func (h *Handler) RunStatus(c echo.Context) error {
	id := c.Param("id")
	tokenRunID, _ := c.Get("runID").(string)
	if tokenRunID != id {
		return echo.NewHTTPError(http.StatusForbidden, "token not valid for this run")
	}
	status, err := CurrentStatus(c.Request().Context(), h.pool, id)
	if err != nil {
		slog.Error("failed to load run status", "run_id", id, "err", err)
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to load run status")
	}
	return c.JSON(http.StatusOK, map[string]string{"status": status})
}

// ReportStatus lets a runner container update the run's intermediate status.
// Only transitions to "planning" and "applying" are permitted here; the worker
// sets all terminal statuses after the container exits.
func (h *Handler) ReportStatus(c echo.Context) error {
	id := c.Param("id")

	// Enforce that the token is scoped to this exact run.
	tokenRunID, _ := c.Get("runID").(string)
	if tokenRunID != id {
		return echo.NewHTTPError(http.StatusForbidden, "token not valid for this run")
	}

	var req struct {
		Status string `json:"status"`
	}
	if err := c.Bind(&req); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}

	allowed := map[string]bool{"planning": true, "applying": true}
	if !allowed[req.Status] {
		return echo.NewHTTPError(http.StatusBadRequest, "only planning/applying may be reported by runner")
	}

	tag, err := h.pool.Exec(c.Request().Context(), `
		UPDATE runs SET status = $1
		WHERE id = $2 AND status NOT IN ('canceled','failed','finished','discarded')
	`, req.Status, id)
	if err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, err.Error())
	}
	if tag.RowsAffected() == 0 {
		return echo.NewHTTPError(http.StatusConflict, "run is in a terminal state")
	}

	audit.Record(c.Request().Context(), h.pool, audit.Event{
		ActorType:    "runner",
		Action:       "run.status." + req.Status,
		ResourceID:   id,
		ResourceType: "run",
	})

	return c.NoContent(http.StatusNoContent)
}

// ReportCost stores infracost monthly cost deltas reported by the runner
// after running `infracost breakdown --path plan.json --format json`.
func (h *Handler) ReportCost(c echo.Context) error {
	id := c.Param("id")

	tokenRunID, _ := c.Get("runID").(string)
	if tokenRunID != id {
		return echo.NewHTTPError(http.StatusForbidden, "token not valid for this run")
	}
	if err := h.requirePlanPhase(c, id); err != nil {
		return err
	}

	var req struct {
		MonthlyCostAdd    float64 `json:"monthly_cost_add"`
		MonthlyCostChange float64 `json:"monthly_cost_change"`
		MonthlyCostRemove float64 `json:"monthly_cost_remove"`
		Currency          string  `json:"currency"`
	}
	if err := c.Bind(&req); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}

	_, err := h.pool.Exec(c.Request().Context(), `
		UPDATE runs SET cost_add = $1, cost_change = $2, cost_remove = $3, cost_currency = $4 WHERE id = $5
	`, req.MonthlyCostAdd, req.MonthlyCostChange, req.MonthlyCostRemove, req.Currency, id)
	if err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, err.Error())
	}

	return c.NoContent(http.StatusNoContent)
}

// ReportCostResources stores the per-resource cost breakdown produced by
// `infracost breakdown --format json` parsing on the runner. The full set of
// resources for the run is replaced in a single transaction.
func (h *Handler) ReportCostResources(c echo.Context) error {
	id := c.Param("id")

	tokenRunID, _ := c.Get("runID").(string)
	if tokenRunID != id {
		return echo.NewHTTPError(http.StatusForbidden, "token not valid for this run")
	}
	if err := h.requirePlanPhase(c, id); err != nil {
		return err
	}

	var req struct {
		Currency  string `json:"currency"`
		Resources []struct {
			Address           string  `json:"address"`
			ResourceType      string  `json:"resource_type"`
			MonthlyCost       float64 `json:"monthly_cost"`
			MonthlyCostBefore float64 `json:"monthly_cost_before"`
			MonthlyCostDelta  float64 `json:"monthly_cost_delta"`
			HourlyCost        float64 `json:"hourly_cost"`
		} `json:"resources"`
	}
	if err := c.Bind(&req); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}

	ctx := c.Request().Context()
	tx, err := h.pool.Begin(ctx)
	if err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, err.Error())
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	if _, err := tx.Exec(ctx, `DELETE FROM run_cost_resources WHERE run_id = $1`, id); err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, err.Error())
	}

	for _, r := range req.Resources {
		if r.Address == "" {
			continue
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO run_cost_resources
			  (run_id, resource_address, resource_type,
			   monthly_cost, monthly_cost_before, monthly_cost_delta,
			   hourly_cost, currency)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		`, id, r.Address, r.ResourceType,
			r.MonthlyCost, r.MonthlyCostBefore, r.MonthlyCostDelta,
			r.HourlyCost, req.Currency); err != nil {
			return echo.NewHTTPError(http.StatusInternalServerError, err.Error())
		}
	}

	if err := tx.Commit(ctx); err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, err.Error())
	}

	return c.NoContent(http.StatusNoContent)
}

// ReportPlanSummary stores the resource change counts reported by the runner
// after running `tofu show -json`. Counts are used for PR comments.
func (h *Handler) ReportPlanSummary(c echo.Context) error {
	id := c.Param("id")

	tokenRunID, _ := c.Get("runID").(string)
	if tokenRunID != id {
		return echo.NewHTTPError(http.StatusForbidden, "token not valid for this run")
	}
	if err := h.requirePlanPhase(c, id); err != nil {
		return err
	}

	var req struct {
		Add     int `json:"add"`
		Change  int `json:"change"`
		Destroy int `json:"destroy"`
	}
	if err := c.Bind(&req); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}

	_, err := h.pool.Exec(c.Request().Context(), `
		UPDATE runs SET plan_add = $1, plan_change = $2, plan_destroy = $3 WHERE id = $4
	`, req.Add, req.Change, req.Destroy, id)
	if err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, err.Error())
	}

	return c.NoContent(http.StatusNoContent)
}

// planHMAC computes HMAC-SHA256 over plan bytes using the server secret key.
func (h *Handler) planHMAC(data []byte) string {
	mac := hmac.New(sha256.New, []byte(h.cfg.SecretKey))
	mac.Write(data)
	return hex.EncodeToString(mac.Sum(nil))
}

// DownloadPlanInternal is the runner-facing plan download endpoint used by the
// apply phase. Authentication is via the runner JWT (aud=runner, runID claim).
// Unlike the user-facing DownloadPlan, this does not require an org check —
// the run token is already scoped to the exact run being fetched.
// The stored HMAC is verified before streaming the plan to guard against
// plan artifact tampering between the plan and apply phases.
func (h *Handler) DownloadPlanInternal(c echo.Context) error {
	id := c.Param("id")

	tokenRunID, _ := c.Get("runID").(string)
	if tokenRunID != id {
		return echo.NewHTTPError(http.StatusForbidden, "token not valid for this run")
	}

	// Fetch stored HMAC — NULL means a pre-migration run; skip verification.
	var storedHMAC *string
	if err := h.pool.QueryRow(c.Request().Context(), `
		SELECT plan_hmac FROM runs WHERE id = $1
	`, id).Scan(&storedHMAC); err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to fetch plan integrity record")
	}

	obj, err := h.storage.GetPlan(c.Request().Context(), id)
	if err != nil {
		return echo.NewHTTPError(http.StatusNotFound, "plan artifact not found in storage")
	}
	defer obj.Close()

	data, err := io.ReadAll(obj)
	if err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to read plan artifact")
	}

	if storedHMAC != nil {
		if !hmac.Equal([]byte(h.planHMAC(data)), []byte(*storedHMAC)) {
			return echo.NewHTTPError(http.StatusForbidden, "plan artifact integrity check failed")
		}
	}

	c.Response().Header().Set("Content-Disposition", `attachment; filename="plan.tfplan"`)
	return c.Blob(http.StatusOK, "application/octet-stream", data)
}

// cacheRel returns the cache key relative to the org prefix from the `*`
// route wildcard. Echo hands percent-encoded bytes over still encoded, so any
// `%` is rejected rather than decoded; the full key rules run in storage.
func cacheRel(c echo.Context) (string, error) {
	rel := c.Param("*")
	if strings.Contains(rel, "%") {
		return "", echo.NewHTTPError(http.StatusBadRequest, "invalid cache key")
	}
	return rel, nil
}

// orgForRunner resolves the org of the calling run. The org comes only from
// the job token: its stack_id claim, then the stack's org. Nothing in the
// path, query string or headers is consulted (D-13).
func (h *Handler) orgForRunner(c echo.Context) (string, error) {
	stackID, _ := c.Get("stackID").(string)
	if stackID == "" {
		return "", echo.NewHTTPError(http.StatusForbidden, "token has no stack")
	}
	var orgID string
	err := h.pool.QueryRow(c.Request().Context(),
		`SELECT org_id FROM stacks WHERE id = $1`, stackID).Scan(&orgID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", echo.NewHTTPError(http.StatusForbidden, "unknown stack")
	}
	if err != nil {
		slog.Error("provider cache: org lookup failed", "stack_id", stackID, "err", err)
		return "", echo.NewHTTPError(http.StatusInternalServerError, "failed to resolve org")
	}
	return orgID, nil
}

// cacheKeyFor resolves the caller's org and validates the key against it, so a
// malformed key is rejected before any storage call.
func (h *Handler) cacheKeyFor(c echo.Context) (orgID, rel string, err error) {
	if rel, err = cacheRel(c); err != nil {
		return "", "", err
	}
	if orgID, err = h.orgForRunner(c); err != nil {
		return "", "", err
	}
	if _, err = storage.ProviderCacheKey(orgID, rel); err != nil {
		return "", "", cacheError(err, "invalid cache key")
	}
	return orgID, rel, nil
}

// cacheError maps storage errors to HTTP errors; the cause of a 500 is logged.
func cacheError(err error, msg string) error {
	switch {
	case errors.Is(err, storage.ErrInvalidCacheKey):
		return echo.NewHTTPError(http.StatusBadRequest, "invalid cache key")
	case errors.Is(err, storage.ErrCacheMiss):
		return echo.NewHTTPError(http.StatusNotFound, "provider not in cache")
	}
	slog.Error("provider cache: "+msg, "err", err)
	return echo.NewHTTPError(http.StatusInternalServerError, msg)
}

// RegisterProviderCacheRoutes registers the provider cache routes on the
// runner-authenticated internal group. The server and the router tests both
// use it, so the tests exercise the real routes.
func (h *Handler) RegisterProviderCacheRoutes(g *echo.Group) {
	g.GET("/provider-cache", h.ListProviderCache)
	g.GET("/provider-cache/*", h.GetProviderCache)
	g.PUT("/provider-cache/*", h.PutProviderCache)
}

// ListProviderCache returns the calling org's provider keys available in the
// cache, filtered by the optional ?platform= query parameter (e.g. linux_amd64).
func (h *Handler) ListProviderCache(c echo.Context) error {
	orgID, err := h.orgForRunner(c)
	if err != nil {
		return err
	}
	keys, err := h.cache.ListProviderCache(c.Request().Context(), orgID, c.QueryParam("platform"))
	if err != nil {
		return cacheError(err, "failed to list provider cache")
	}
	if keys == nil {
		keys = []string{}
	}
	return c.JSON(http.StatusOK, map[string][]string{"keys": keys})
}

// GetProviderCache streams a cached provider binary to the runner.
// The key is the path relative to TF_PLUGIN_CACHE_DIR, e.g.
// registry.terraform.io/hashicorp/aws/5.0.0/linux_amd64/terraform-provider-aws_v5.0.0_x5
func (h *Handler) GetProviderCache(c echo.Context) error {
	orgID, rel, err := h.cacheKeyFor(c)
	if err != nil {
		return err
	}
	obj, err := h.cache.GetProviderCache(c.Request().Context(), orgID, rel)
	if err != nil {
		return cacheError(err, "failed to read provider cache")
	}
	defer obj.Close()
	filename := path.Base(rel)
	c.Response().Header().Set("Content-Disposition", `attachment; filename="`+filename+`"`)
	return c.Stream(http.StatusOK, "application/octet-stream", obj)
}

// PutProviderCache stores a provider binary uploaded by the runner.
// The runner checks existence before uploading, so duplicates are rare.
func (h *Handler) PutProviderCache(c echo.Context) error {
	orgID, rel, err := h.cacheKeyFor(c)
	if err != nil {
		return err
	}
	const maxSize = 600 * 1024 * 1024
	size := c.Request().ContentLength
	if size > maxSize {
		return echo.NewHTTPError(http.StatusRequestEntityTooLarge, "provider binary exceeds 600 MB limit")
	}
	// LimitReader guards against chunked uploads where ContentLength is -1.
	body := io.LimitReader(c.Request().Body, maxSize)
	if err := h.cache.PutProviderCache(c.Request().Context(), orgID, rel, body, size); err != nil {
		return cacheError(err, "failed to store provider binary")
	}
	return c.NoContent(http.StatusNoContent)
}

// UploadPlan receives the binary plan artifact from the runner and stores it in MinIO.
// The plan is stored keyed by run ID and the URL is recorded on the run row.
func (h *Handler) UploadPlan(c echo.Context) error {
	id := c.Param("id")

	tokenRunID, _ := c.Get("runID").(string)
	if tokenRunID != id {
		return echo.NewHTTPError(http.StatusForbidden, "token not valid for this run")
	}
	if err := h.requirePlanPhase(c, id); err != nil {
		return err
	}

	body, err := io.ReadAll(io.LimitReader(c.Request().Body, 512*1024*1024)) // 512 MB cap
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "failed to read plan body")
	}

	if err := h.storage.PutPlan(c.Request().Context(), id, body); err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to store plan artifact")
	}

	planKey := "plans/" + id + ".tfplan"
	if _, err := h.pool.Exec(c.Request().Context(), `
		UPDATE runs SET plan_url = $1, plan_hmac = $2 WHERE id = $3
	`, planKey, h.planHMAC(body), id); err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to record plan metadata")
	}

	return c.NoContent(http.StatusNoContent)
}

// UploadPlanJSON receives the JSON representation of the plan (tofu show -json)
// and stores it in MinIO for later diffing between runs.
func (h *Handler) UploadPlanJSON(c echo.Context) error {
	id := c.Param("id")

	tokenRunID, _ := c.Get("runID").(string)
	if tokenRunID != id {
		return echo.NewHTTPError(http.StatusForbidden, "token not valid for this run")
	}
	if err := h.requirePlanPhase(c, id); err != nil {
		return err
	}

	body, err := io.ReadAll(io.LimitReader(c.Request().Body, 64*1024*1024)) // 64 MB cap
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "failed to read plan JSON body")
	}

	if err := h.storage.PutPlanJSON(c.Request().Context(), id, body); err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to store plan JSON")
	}

	return c.NoContent(http.StatusNoContent)
}
