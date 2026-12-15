// SPDX-License-Identifier: AGPL-3.0-or-later

package pulumistate

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/labstack/echo/v4"
	"github.com/ponack/crucible-iap/internal/audit"
)

// ErrStateBusy means something may still be writing this stack's state.
var ErrStateBusy = errors.New("an update or an external apply may still be writing this stack's state")

// stateBusy is the guard every operator action shares. An external apply stays
// unresolved until it is confirmed stopped: cancel, failure and expiry do not
// prove that. The caller holds the stack lock.
func stateBusy(ctx context.Context, tx pgx.Tx, stackID string) error {
	var busy bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM pulumi_updates WHERE stack_id = $1 AND NOT dry_run
		         AND completed_at IS NULL AND lease_expires_at > clock_timestamp())
		    OR EXISTS (SELECT 1 FROM runs WHERE stack_id = $1 AND pulumi_dispatch_mode = 'external'
		         AND pulumi_dispatch_expires_at IS NOT NULL AND pulumi_dispatch_finished_at IS NULL)
	`, stackID).Scan(&busy); err != nil {
		return err
	}
	if busy {
		return ErrStateBusy
	}
	return nil
}

func (h *ControlHandler) authorizeInstanceAdmin(c echo.Context) (operator, error) {
	op, saRole, err := h.stackOperator(c)
	if err != nil {
		return op, err
	}
	_, instance, err := h.adminRoles(c.Request().Context(), op, saRole)
	if err != nil {
		return op, controlError("check instance admin", err)
	}
	if !instance {
		return op, echo.NewHTTPError(http.StatusForbidden, "instance admin access required")
	}
	return op, nil
}

// Adoption shows the open review with its eligible candidates.
func (h *ControlHandler) Adoption(c echo.Context) error {
	op, err := h.authorizeInstanceAdmin(c)
	if err != nil {
		return err
	}
	review, err := h.adopter.Pending(c.Request().Context(), op.orgID, op.stackID)
	if err != nil {
		return controlError("read review", err)
	}
	if review == nil {
		return echo.NewHTTPError(http.StatusNotFound, "nothing is awaiting review")
	}
	return c.JSON(http.StatusOK, review)
}

// ConfirmAdoption adopts exactly the candidate that was reviewed.
func (h *ControlHandler) ConfirmAdoption(c echo.Context) error {
	op, err := h.authorizeInstanceAdmin(c)
	if err != nil {
		return err
	}
	var in struct {
		RequestID   string `json:"request_id"`
		CandidateID string `json:"candidate_id"`
	}
	if err := c.Bind(&in); err != nil || in.RequestID == "" || in.CandidateID == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "request_id and candidate_id are required")
	}
	err = h.adopter.Confirm(c.Request().Context(), op.orgID, op.stackID, in.RequestID, in.CandidateID, op.actorID)
	switch {
	case errors.Is(err, ErrReviewNotFound):
		return echo.NewHTTPError(http.StatusNotFound, err.Error())
	case errors.Is(err, ErrReviewStale), errors.Is(err, ErrStateBusy):
		return echo.NewHTTPError(http.StatusConflict, err.Error())
	case err != nil:
		return controlError("confirm adoption", err)
	}
	return c.NoContent(http.StatusNoContent)
}

// mutate runs an operator change under the stack lock and commits it together
// with its audit entry.
func (h *ControlHandler) mutate(c echo.Context, op operator, step string,
	change func(context.Context, pgx.Tx) (audit.Event, error)) error {
	ctx := c.Request().Context()
	tx, err := h.pool.Begin(ctx)
	if err != nil {
		return controlError("begin", err)
	}
	defer tx.Rollback(ctx)
	if err := lockStack(ctx, tx, op.stackID); err != nil {
		return controlError("lock stack", err)
	}
	event, err := change(ctx, tx)
	var httpErr *echo.HTTPError
	switch {
	case errors.As(err, &httpErr):
		return httpErr
	case errors.Is(err, ErrStateBusy), errors.Is(err, ErrReviewStale):
		return echo.NewHTTPError(http.StatusConflict, err.Error())
	case errors.Is(err, ErrReviewNotFound):
		return echo.NewHTTPError(http.StatusNotFound, err.Error())
	case err != nil:
		return controlError(step, err)
	}
	var eventID int64
	if event.Action != "" { // an exact repeat changes and records nothing
		if eventID, err = h.appendAudit(ctx, tx, event); err != nil {
			return controlError("audit "+step, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return controlError("commit", err)
	}
	if eventID != 0 {
		audit.Deliver(ctx, eventID, op.orgID)
	}
	return c.NoContent(http.StatusNoContent)
}

// StartEmpty authorizes the next managed init of a stack whose state is
// missing. It deletes nothing.
func (h *ControlHandler) StartEmpty(c echo.Context) error {
	op, err := h.authorizeTransfer(c)
	if err != nil {
		return err
	}
	var in struct {
		RequestID string `json:"request_id"`
		Confirm   bool   `json:"confirm"`
	}
	if err := c.Bind(&in); err != nil || in.RequestID == "" || !in.Confirm {
		return echo.NewHTTPError(http.StatusBadRequest, "request_id and confirm are required")
	}
	return h.mutate(c, op, "start empty", func(ctx context.Context, tx pgx.Tx) (audit.Event, error) {
		var none audit.Event
		if err := stateBusy(ctx, tx, op.stackID); err != nil {
			return none, err
		}
		if err := h.adopter.RecheckMissingDecision(ctx, tx, op.orgID, op.stackID, in.RequestID); err != nil {
			return none, err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE stacks SET pulumi_start_empty_at = clock_timestamp(), pulumi_start_empty_request_id = $2 WHERE id = $1
		`, op.stackID, in.RequestID); err != nil {
			return none, err
		}
		if _, err := tx.Exec(ctx, `
			UPDATE pulumi_adoption_requests SET resolved_at = now(), resolved_by = NULLIF($2, '')::uuid,
			  resolution = 'dismissed' WHERE id = $1
		`, in.RequestID, op.actorID); err != nil {
			return none, err
		}
		return op.event("pulumi.state.start_empty_approved", c.RealIP(),
			map[string]any{"request_id": in.RequestID}), nil
	})
}

type switchRequest struct {
	id, targetMode string
	fingerprint    *string
	sourceEpoch    int64
	revision       int64
}

// Transition actions, each naming what the administrator reviewed.
const (
	actionUseExternal = "use_external"
	actionUseManaged  = "use_managed"  // no checkpoint yet; the legacy guard still applies at init
	actionUseExisting = "use_existing" // return to the retained checkpoint
)

func requiredAction(targetMode string, revision int64) string {
	switch {
	case targetMode == "external":
		return actionUseExternal
	case revision > 0:
		return actionUseExisting
	default:
		return actionUseManaged
	}
}

// ApproveTransition records approval of one proposed backend switch. Dispatch
// consumes it.
func (h *ControlHandler) ApproveTransition(c echo.Context) error {
	op, err := h.authorizeTransfer(c)
	if err != nil {
		return err
	}
	var in struct {
		RequestID string `json:"request_id"`
		Action    string `json:"action"`
	}
	if err := c.Bind(&in); err != nil || in.RequestID == "" || in.Action == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "request_id and action are required")
	}
	return h.mutate(c, op, "approve transition", func(ctx context.Context, tx pgx.Tx) (audit.Event, error) {
		return approveSwitch(ctx, tx, op, in.RequestID, in.Action, c.RealIP())
	})
}

// currentSwitch returns the stack's proposal if it still describes the stack.
func currentSwitch(ctx context.Context, tx pgx.Tx, stackID, requestID string) (switchRequest, error) {
	r := switchRequest{id: requestID}
	var epoch, revision int64
	err := tx.QueryRow(ctx, `
		SELECT r.target_mode, r.target_fingerprint, r.source_epoch, r.expected_revision, s.pulumi_backend_epoch,
		       COALESCE((SELECT revision FROM pulumi_states WHERE stack_id = s.id), -1)
		FROM pulumi_backend_switch_requests r JOIN stacks s ON s.id = r.stack_id
		WHERE r.stack_id = $1 AND r.id::text = $2
	`, stackID, requestID).Scan(&r.targetMode, &r.fingerprint, &r.sourceEpoch, &r.revision, &epoch, &revision)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, echo.NewHTTPError(http.StatusNotFound, "backend switch request not found")
	}
	if err != nil {
		return r, err
	}
	if r.sourceEpoch != epoch || r.revision != revision {
		return r, echo.NewHTTPError(http.StatusConflict, "the stack changed since this switch was proposed; start a new run")
	}
	return r, nil
}

func approveSwitch(ctx context.Context, tx pgx.Tx, op operator, requestID, action, ip string) (audit.Event, error) {
	var none audit.Event
	if err := stateBusy(ctx, tx, op.stackID); err != nil {
		return none, err
	}
	r, err := currentSwitch(ctx, tx, op.stackID, requestID)
	if err != nil {
		return none, err
	}
	if action != requiredAction(r.targetMode, r.revision) {
		return none, echo.NewHTTPError(http.StatusConflict, "action does not match this switch; reload and review again")
	}
	tag, err := tx.Exec(ctx, `
		UPDATE stacks SET pulumi_approved_mode = $2, pulumi_approved_fingerprint = $3, pulumi_approved_revision = $4,
		  pulumi_approved_epoch = $5, pulumi_backend_confirmed_at = clock_timestamp()
		WHERE id = $1 AND (pulumi_approved_mode, pulumi_approved_fingerprint, pulumi_approved_revision, pulumi_approved_epoch)
		  IS DISTINCT FROM ($2::text, $3::text, $4::bigint, $5::bigint)
	`, op.stackID, r.targetMode, r.fingerprint, r.revision, r.sourceEpoch)
	if err != nil || tag.RowsAffected() == 0 {
		return none, err
	}
	return op.event("pulumi.backend.switch_approved", ip, map[string]any{
		"request_id": r.id, "target_mode": r.targetMode, "action": action,
		"revision": strconv.FormatInt(r.revision, 10),
	}), nil
}

// ConfirmStopped records an administrator's check that an external apply is no
// longer running, after its deadline, when no trustworthy report arrived.
func (h *ControlHandler) ConfirmStopped(c echo.Context) error {
	op, err := h.authorizeTransfer(c)
	if err != nil {
		return err
	}
	var in struct {
		RunID   string `json:"run_id"`
		Stopped bool   `json:"confirm_stopped"`
	}
	if err := c.Bind(&in); err != nil || in.RunID == "" || !in.Stopped {
		return echo.NewHTTPError(http.StatusBadRequest, "run_id and confirm_stopped are required")
	}
	return h.mutate(c, op, "confirm stopped", func(ctx context.Context, tx pgx.Tx) (audit.Event, error) {
		tag, err := tx.Exec(ctx, `
			UPDATE runs SET pulumi_dispatch_finished_at = clock_timestamp()
			WHERE id::text = $1 AND stack_id = $2 AND pulumi_dispatch_mode = 'external'
			  AND pulumi_dispatch_finished_at IS NULL AND pulumi_dispatch_expires_at < clock_timestamp()
		`, in.RunID, op.stackID)
		if err != nil {
			return audit.Event{}, err
		}
		if tag.RowsAffected() == 0 {
			return audit.Event{}, echo.NewHTTPError(http.StatusConflict,
				"this run has no external apply past its deadline awaiting confirmation")
		}
		return op.event("pulumi.dispatch.stop_confirmed", c.RealIP(), map[string]any{"run_id": in.RunID}), nil
	})
}

type decisionSummary struct {
	ID      string `json:"id"`
	Outcome string `json:"outcome"`
	Project string `json:"project"`
	Name    string `json:"name"`
	Reason  string `json:"reason"`
}

type switchSummary struct {
	ID               string `json:"id"`
	TargetMode       string `json:"target_mode"`
	RunID            string `json:"run_id,omitempty"`
	ExpectedRevision string `json:"expected_revision"`
	Action           string `json:"action"`
}

type dispatchSummary struct {
	RunID       string    `json:"run_id"`
	ExpiresAt   time.Time `json:"expires_at"`
	Confirmable bool      `json:"confirmable"`
}

// adminStatus adds what only administrators may act on. Candidates stay behind
// the instance-admin adoption route.
func (h *ControlHandler) adminStatus(ctx context.Context, op operator, out *stateStatus) error {
	review, err := h.adopter.Pending(ctx, op.orgID, op.stackID)
	if err != nil {
		return err
	}
	if review != nil {
		out.Decision = &decisionSummary{review.ID, review.Outcome, review.Project, review.Name, review.Reason}
	}
	var s switchSummary
	var revision int64
	err = h.pool.QueryRow(ctx, `
		SELECT id, target_mode, COALESCE(requested_by_run_id::text, ''), expected_revision
		FROM pulumi_backend_switch_requests WHERE stack_id = $1
	`, op.stackID).Scan(&s.ID, &s.TargetMode, &s.RunID, &revision)
	switch {
	case err == nil:
		s.ExpectedRevision, s.Action = strconv.FormatInt(revision, 10), requiredAction(s.TargetMode, revision)
		out.BackendSwitch = &s
	case !errors.Is(err, pgx.ErrNoRows):
		return err
	}
	var d dispatchSummary
	err = h.pool.QueryRow(ctx, `
		SELECT id, pulumi_dispatch_expires_at, pulumi_dispatch_expires_at < clock_timestamp()
		FROM runs WHERE stack_id = $1 AND pulumi_dispatch_mode = 'external'
		  AND pulumi_dispatch_expires_at IS NOT NULL AND pulumi_dispatch_finished_at IS NULL
		ORDER BY pulumi_dispatch_expires_at LIMIT 1
	`, op.stackID).Scan(&d.RunID, &d.ExpiresAt, &d.Confirmable)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err == nil {
		out.UnconfirmedDispatch = &d
	}
	return err
}

// startEmptyApproved checks at init time that the administrator's decision
// still matches everything it was based on, apart from the marker itself.
func startEmptyApproved(ctx context.Context, tx pgx.Tx, orgID, stackID string, ev legacyEvidence) (bool, error) {
	var requestID *string
	if err := tx.QueryRow(ctx, `SELECT pulumi_start_empty_request_id::text FROM stacks WHERE id = $1`,
		stackID).Scan(&requestID); err != nil || requestID == nil {
		return false, err
	}
	r, err := loadReview(ctx, tx, orgID, stackID, *requestID)
	if errors.Is(err, ErrReviewNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	now, reviewed := snapshot(ev, legacyMissingHistory), r.evidence
	now.StartEmptyAt, reviewed.StartEmptyAt = nil, nil
	return r.outcome == legacyMissingHistory && r.resolution == "dismissed" && now.equal(reviewed), nil
}
