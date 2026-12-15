// SPDX-License-Identifier: AGPL-3.0-or-later

package pulumistate

import (
	"net/http"
	"strings"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	"github.com/labstack/echo/v4"
)

const claimsKey = "crucible.pulumi.job"

// jobIdentity comes from the signed job grant, independently of route names.
type jobIdentity struct {
	jwt.RegisteredClaims
	RunID   string `json:"run_id"`
	StackID string `json:"stack_id"`
	Phase   string `json:"phase"`
	Managed bool   `json:"pulumi_managed"`
}

func jobClaims(c echo.Context) *jobIdentity {
	return c.Get(claimsKey).(*jobIdentity)
}

// TokenAuth validates the Pulumi service client's job credential.
func TokenAuth(secretKey string) echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			raw, ok := strings.CutPrefix(c.Request().Header.Get(echo.HeaderAuthorization), "token ")
			claims := new(jobIdentity)
			if !ok || !parseJobToken(raw, secretKey, claims) {
				return pulumiError(c, http.StatusUnauthorized, "invalid run token")
			}
			c.Set(claimsKey, claims)
			return next(c)
		}
	}
}

func parseJobToken(raw, secretKey string, claims *jobIdentity) bool {
	_, err := jwt.ParseWithClaims(raw, claims, func(*jwt.Token) (any, error) {
		return []byte(secretKey), nil
	}, jwt.WithValidMethods([]string{"HS256"}), jwt.WithAudience("runner"), jwt.WithExpirationRequired())
	if err != nil || !claims.Managed {
		return false
	}
	run, runErr := uuid.Parse(claims.RunID)
	stack, stackErr := uuid.Parse(claims.StackID)
	if runErr != nil || stackErr != nil || run == uuid.Nil || stack == uuid.Nil {
		return false
	}
	claims.RunID, claims.StackID = run.String(), stack.String()
	return true
}
