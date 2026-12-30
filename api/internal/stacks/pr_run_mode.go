// SPDX-License-Identifier: AGPL-3.0-or-later
package stacks

import (
	"net/http"

	"github.com/labstack/echo/v4"
	"github.com/ponack/crucible-iap/internal/access"
)

// checkPRRunMode validates a change to how pull request runs start. Letting
// them start without approval exposes the stack's credentials to anyone who can
// push a branch, so it needs write access to this stack.
func (h *Handler) checkPRRunMode(c echo.Context, stackID, orgID string, mode *string) error {
	if mode == nil {
		return nil
	}
	if *mode != "off" && *mode != "approval" && *mode != "auto" {
		return echo.NewHTTPError(http.StatusBadRequest, "pr_run_mode must be off, approval or auto")
	}
	if saRole, ok := c.Get("saRole").(string); ok && saRole != "" {
		return nil
	}
	userID, _ := c.Get("userID").(string)
	role, err := access.StackRole(c.Request().Context(), h.pool, stackID, userID, orgID)
	if err != nil || role == "" || role == "viewer" {
		return echo.NewHTTPError(http.StatusForbidden, "insufficient permissions for this stack")
	}
	return nil
}
