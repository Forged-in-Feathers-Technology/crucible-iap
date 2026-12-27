// SPDX-License-Identifier: AGPL-3.0-or-later
package middleware

import (
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/labstack/echo/v4"
)

// stackRoutes lists every path parameter name under which routes take a stack.
var stackRoutes = []string{"id", "stackID"}

// stackParam returns the stack parameter name of a route path, or "".
func stackParam(path string) string {
	for _, name := range stackRoutes {
		route := "/api/v1/stacks/:" + name
		if path == route || strings.HasPrefix(path, route+"/") {
			return name
		}
	}
	return ""
}

// RequireStackInOrg answers 404 for every /stacks/{stack} route when the stack is
// not in the caller's organisation. It guards the whole prefix so that a new
// stack route cannot forget the check. It does not apply stack member roles.
func RequireStackInOrg(pool *pgxpool.Pool) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			param := stackParam(c.Path())
			if param == "" {
				return next(c)
			}
			notFound := echo.NewHTTPError(http.StatusNotFound, "stack not found")
			orgID, _ := c.Get("orgID").(string)
			stackID, err := uuid.Parse(c.Param(param))
			if err != nil || orgID == "" {
				return notFound
			}
			var found bool
			err = pool.QueryRow(c.Request().Context(),
				`SELECT TRUE FROM stacks WHERE id = $1 AND org_id = $2`, stackID, orgID).Scan(&found)
			if errors.Is(err, pgx.ErrNoRows) {
				return notFound
			}
			if err != nil {
				slog.Error("stack scope: lookup failed", "stack_id", stackID, "err", err)
				return echo.NewHTTPError(http.StatusInternalServerError, "failed to load stack")
			}
			return next(c)
		}
	}
}
