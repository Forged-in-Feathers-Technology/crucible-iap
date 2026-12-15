// SPDX-License-Identifier: AGPL-3.0-or-later

package pulumistate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/labstack/echo/v4"
	"github.com/ponack/crucible-iap/internal/access"
	"github.com/ponack/crucible-iap/internal/audit"
)

// ControlHandler serves the signed-in operator's view of managed state. It is
// separate from Handler, which speaks the Pulumi protocol to job tokens.
type ControlHandler struct {
	pool        *pgxpool.Pool
	adopter     *LegacyAdopter
	appendAudit func(context.Context, pgx.Tx, audit.Event) (int64, error)
}

func NewControlHandler(pool *pgxpool.Pool, adopter *LegacyAdopter) *ControlHandler {
	return &ControlHandler{pool: pool, adopter: adopter, appendAudit: audit.Append}
}

// Register mounts the routes on the authenticated API group.
func (h *ControlHandler) Register(api *echo.Group, member echo.MiddlewareFunc) {
	api.GET("/stacks/:id/pulumi-state", h.Status)
	api.POST("/stacks/:id/pulumi-state/acknowledge", h.Acknowledge, member)
	api.GET("/stacks/:id/pulumi-state/checkpoint", h.Download)
	api.PUT("/stacks/:id/pulumi-state/checkpoint", h.Upload)
	api.GET("/stacks/:id/pulumi-state/adoption", h.Adoption)
	api.POST("/stacks/:id/pulumi-state/adoption/confirm", h.ConfirmAdoption)
	api.POST("/stacks/:id/pulumi-state/start-empty", h.StartEmpty)
	api.POST("/stacks/:id/pulumi-state/backend-transition", h.ApproveTransition)
	api.POST("/stacks/:id/pulumi-state/confirm-stopped", h.ConfirmStopped)
}

type pendingOperation struct {
	URN  string `json:"urn"`
	Type string `json:"type"`
}

type capabilities struct {
	Acknowledge bool `json:"acknowledge"`
	Transfer    bool `json:"transfer"` // also start-empty, backend switch and confirm-stopped
	Adopt       bool `json:"adopt"`
}

type stateStatus struct {
	Exists            bool               `json:"exists"`
	Project           string             `json:"project,omitempty"`
	Name              string             `json:"name,omitempty"`
	Revision          string             `json:"revision,omitempty"` // string: exceeds JS integer precision in principle
	ResourceCount     int                `json:"resource_count"`
	PendingCount      int                `json:"pending_count"`
	PendingOperations []pendingOperation `json:"pending_operations,omitempty"` // only for callers who may acknowledge
	InvalidCheckpoint bool               `json:"invalid_checkpoint"`
	Capabilities      capabilities       `json:"capabilities"`

	// Administrators only.
	Decision            *decisionSummary `json:"decision,omitempty"`
	BackendSwitch       *switchSummary   `json:"backend_switch,omitempty"`
	UnconfirmedDispatch *dispatchSummary `json:"unconfirmed_dispatch,omitempty"`
}

type operator struct {
	stackID, orgID string
	actorID        string // empty for service accounts, which have no user row
	serviceAccount string
	canConfirm     bool
}

// stackOperator identifies the caller and requires a Pulumi stack in the
// active org. saRole is set only for service accounts.
func (h *ControlHandler) stackOperator(c echo.Context) (op operator, saRole string, err error) {
	op.stackID = c.Param("id")
	op.orgID, _ = c.Get("orgID").(string)
	userID, _ := c.Get("userID").(string)

	var found bool
	err = h.pool.QueryRow(c.Request().Context(), `
		SELECT EXISTS (SELECT 1 FROM stacks WHERE id::text = $1 AND org_id::text = $2 AND tool = 'pulumi')
	`, op.stackID, op.orgID).Scan(&found)
	if err != nil {
		return op, "", controlError("check stack", err)
	}
	if !found || userID == "" {
		return op, "", echo.NewHTTPError(http.StatusNotFound, "stack not found")
	}
	if saRole, _ = c.Get("saRole").(string); saRole != "" {
		op.serviceAccount = strings.TrimPrefix(userID, "sa:")
		return op, saRole, nil
	}
	op.actorID = userID
	return op, "", nil
}

// authorize mirrors who may confirm an apply: org member or above, and on the
// stack anything but viewer. Service accounts are judged by their token role.
func (h *ControlHandler) authorize(c echo.Context) (operator, string, error) {
	op, saRole, err := h.stackOperator(c)
	if err != nil {
		return op, saRole, err
	}
	if saRole != "" {
		op.canConfirm = saRole == "member" || saRole == "admin"
		return op, saRole, nil
	}
	ctx := c.Request().Context()
	role, err := access.StackRole(ctx, h.pool, op.stackID, op.actorID, op.orgID)
	if err != nil || role == "" {
		return op, "", echo.NewHTTPError(http.StatusForbidden, "insufficient permissions for this stack")
	}
	var orgRole string
	if err := h.pool.QueryRow(ctx, `SELECT role FROM organization_members WHERE org_id = $1 AND user_id = $2`,
		op.orgID, op.actorID).Scan(&orgRole); err != nil {
		return op, "", controlError("check membership", err)
	}
	op.canConfirm = role != "viewer" && (orgRole == "member" || orgRole == "admin")
	return op, "", nil
}

func controlError(step string, err error) error {
	slog.Error("pulumi state control: "+step+" failed", "err", err)
	return echo.NewHTTPError(http.StatusInternalServerError, "could not access Pulumi state")
}

// Status reports revision and blocks without exposing resources, outputs or secrets.
func (h *ControlHandler) Status(c echo.Context) error {
	op, saRole, err := h.authorize(c)
	if err != nil {
		return err
	}
	admin, instance, err := h.adminRoles(c.Request().Context(), op, saRole)
	if err != nil {
		return controlError("check admin permission", err)
	}
	out := stateStatus{Capabilities: capabilities{Acknowledge: op.canConfirm, Transfer: admin || instance, Adopt: instance}}
	if admin || instance {
		if err := h.adminStatus(c.Request().Context(), op, &out); err != nil {
			return controlError("read admin status", err)
		}
	}
	var revision int64
	var compressed []byte
	err = h.pool.QueryRow(c.Request().Context(), `
		SELECT project, name, revision, resource_count, pending_ops, invalid_checkpoint_at IS NOT NULL, deployment
		FROM pulumi_states WHERE stack_id = $1 AND org_id = $2
	`, op.stackID, op.orgID).Scan(&out.Project, &out.Name, &revision, &out.ResourceCount,
		&out.PendingCount, &out.InvalidCheckpoint, &compressed)
	if errors.Is(err, pgx.ErrNoRows) {
		return c.JSON(http.StatusOK, out)
	}
	if err != nil {
		return controlError("read state", err)
	}
	out.Exists, out.Revision = true, strconv.FormatInt(revision, 10)
	if op.canConfirm && out.PendingCount > 0 {
		if out.PendingOperations, err = pendingOperations(compressed); err != nil {
			return controlError("read pending operations", err)
		}
	}
	return c.JSON(http.StatusOK, out)
}

func pendingOperations(compressed []byte) ([]pendingOperation, error) {
	raw, err := decompressDeployment(compressed)
	if err != nil {
		return nil, err
	}
	var deployment struct {
		Pending []struct {
			Resource struct {
				URN string `json:"urn"`
			} `json:"resource"`
			Type string `json:"type"`
		} `json:"pending_operations"`
	}
	if err := json.Unmarshal(raw, &deployment); err != nil {
		return nil, err
	}
	out := make([]pendingOperation, 0, len(deployment.Pending))
	for _, p := range deployment.Pending {
		out = append(out, pendingOperation{URN: p.Resource.URN, Type: p.Type})
	}
	return out, nil
}

type acknowledgement struct {
	Revision             string `json:"revision"`
	ClearPending         bool   `json:"clear_pending"`
	AcceptLastCheckpoint bool   `json:"accept_last_checkpoint"` // confirms the risk of an invalid-checkpoint flag
}

// Acknowledge drops reviewed blocks. It changes only Crucible's record and
// starts no cloud operation.
func (h *ControlHandler) Acknowledge(c echo.Context) error {
	op, _, err := h.authorize(c)
	if err != nil {
		return err
	}
	if !op.canConfirm {
		return echo.NewHTTPError(http.StatusForbidden, "insufficient permissions for this stack")
	}
	var in acknowledgement
	if err := c.Bind(&in); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid request body")
	}
	reviewed, err := strconv.ParseInt(in.Revision, 10, 64)
	if err != nil || (!in.ClearPending && !in.AcceptLastCheckpoint) {
		return echo.NewHTTPError(http.StatusBadRequest, "revision and at least one block to clear are required")
	}

	ctx := c.Request().Context()
	tx, err := h.pool.Begin(ctx)
	if err != nil {
		return controlError("begin", err)
	}
	defer tx.Rollback(ctx)
	eventID, err := h.acknowledge(ctx, tx, op, reviewed, in, c.RealIP())
	if err != nil {
		var httpErr *echo.HTTPError
		if errors.As(err, &httpErr) {
			return httpErr
		}
		return controlError("acknowledge", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return controlError("commit", err)
	}
	audit.Deliver(ctx, eventID, op.orgID)
	return c.NoContent(http.StatusNoContent)
}

type blockedState struct {
	revision   int64
	pending    int
	invalid    bool
	compressed []byte
}

// lockReviewed locks stack then checkpoint and refuses anything that moved
// since the operator looked.
func lockReviewed(ctx context.Context, tx pgx.Tx, op operator, reviewed int64) (blockedState, error) {
	var s blockedState
	if err := lockStack(ctx, tx, op.stackID); err != nil {
		return s, err
	}
	err := tx.QueryRow(ctx, `
		SELECT revision, pending_ops, invalid_checkpoint_at IS NOT NULL, deployment
		FROM pulumi_states WHERE stack_id = $1 AND org_id = $2 FOR UPDATE
	`, op.stackID, op.orgID).Scan(&s.revision, &s.pending, &s.invalid, &s.compressed)
	if errors.Is(err, pgx.ErrNoRows) {
		return s, echo.NewHTTPError(http.StatusNotFound, "no managed state for this stack")
	}
	if err != nil {
		return s, err
	}
	if err := stateBusy(ctx, tx, op.stackID); errors.Is(err, ErrStateBusy) {
		return s, echo.NewHTTPError(http.StatusConflict, err.Error())
	} else if err != nil {
		return s, err
	}
	if s.revision != reviewed {
		return s, echo.NewHTTPError(http.StatusConflict, "state changed since it was reviewed; reload and review again")
	}
	return s, nil
}

func (h *ControlHandler) acknowledge(ctx context.Context, tx pgx.Tx, op operator, reviewed int64, in acknowledgement, ip string) (int64, error) {
	s, err := lockReviewed(ctx, tx, op, reviewed)
	if err != nil {
		return 0, err
	}
	clearPending := in.ClearPending && s.pending > 0
	clearInvalid := in.AcceptLastCheckpoint && s.invalid
	if !clearPending && !clearInvalid {
		return 0, echo.NewHTTPError(http.StatusConflict, "nothing to acknowledge")
	}
	cleared := 0
	if clearPending {
		if s.compressed, err = withoutPending(s.compressed); err != nil {
			return 0, err
		}
		cleared, s.pending = s.pending, 0
	}
	if _, err := tx.Exec(ctx, `
		UPDATE pulumi_states SET revision = revision + 1, updated_at = now(), deployment = $2, pending_ops = $3,
		  invalid_checkpoint_at = CASE WHEN $4 THEN NULL ELSE invalid_checkpoint_at END
		WHERE stack_id = $1
	`, op.stackID, s.compressed, s.pending, clearInvalid); err != nil {
		return 0, err
	}
	detail := map[string]any{"revision": strconv.FormatInt(reviewed, 10), "count": cleared,
		"accepted_last_checkpoint": clearInvalid}
	return h.appendAudit(ctx, tx, op.event("pulumi.state.pending_acknowledged", ip, detail))
}

func (op operator) event(action, ip string, detail map[string]any) audit.Event {
	actorType := "user"
	if op.serviceAccount != "" {
		actorType = "service_account"
		detail["service_account_id"] = op.serviceAccount
	}
	raw, _ := json.Marshal(detail) // strings, ints and bools always marshal
	return audit.Event{
		ActorID: op.actorID, ActorType: actorType, Action: action, ResourceID: op.stackID,
		ResourceType: "stack", OrgID: op.orgID, IPAddress: ip, Context: raw,
	}
}

// withoutPending removes only pending_operations. Other fields, including ones
// this version does not know, keep their values.
func withoutPending(compressed []byte) ([]byte, error) {
	raw, err := decompressDeployment(compressed)
	if err != nil {
		return nil, err
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, err
	}
	delete(fields, "pending_operations")
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(fields); err != nil {
		return nil, err
	}
	return compressDeployment(bytes.TrimSpace(out.Bytes()))
}
