// SPDX-License-Identifier: AGPL-3.0-or-later
package auth

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	gooidc "github.com/coreos/go-oidc/v3/oidc"
	"github.com/jackc/pgx/v5"
	"github.com/labstack/echo/v4"
)

type oidcIdentity struct {
	userID, orgID, email, name string
}

var errIdentityMismatch = echo.NewHTTPError(http.StatusForbidden,
	"this email belongs to an account linked to a different identity")

// emailUnverified reports whether the provider explicitly marked the address
// unverified. Some providers send the claim as a string, and many omit it.
func emailUnverified(claim any) bool {
	if s, ok := claim.(string); ok {
		return strings.EqualFold(s, "false")
	}
	return claim == false
}

// signIn turns a verified ID token into a provisioned user with up-to-date
// group memberships. Errors are safe to return to the client.
func (h *Handler) signIn(ctx context.Context, idToken *gooidc.IDToken) (oidcIdentity, error) {
	var claims struct {
		Email         string   `json:"email"`
		EmailVerified any      `json:"email_verified"`
		Name          string   `json:"name"`
		Picture       string   `json:"picture"`
		Groups        []string `json:"groups"`
	}
	var id oidcIdentity
	if err := idToken.Claims(&claims); err != nil {
		return id, echo.NewHTTPError(http.StatusInternalServerError, "failed to parse claims")
	}
	if claims.Email == "" || idToken.Subject == "" {
		return id, echo.NewHTTPError(http.StatusForbidden, "identity provider did not send an email address and subject")
	}
	if emailUnverified(claims.EmailVerified) && !h.cfg.OIDCAllowUnverifiedEmail {
		slog.Warn("oidc sign-in rejected: provider reports the email as unverified", "subject", idToken.Subject)
		return id, echo.NewHTTPError(http.StatusForbidden, "identity provider reports this email address as unverified")
	}

	email, err := h.resolveEmail(ctx, idToken.Issuer, idToken.Subject, claims.Email)
	if err != nil {
		return id, provisionError(err)
	}
	id.email, id.name = email, claims.Name
	id.userID, id.orgID, err = h.upsertUser(ctx, email, claims.Name, claims.Picture)
	if err != nil {
		return id, provisionError(err)
	}
	if err := h.bindIdentity(ctx, id.userID, idToken.Issuer, idToken.Subject); err != nil {
		return id, provisionError(err)
	}
	// A failure here could leave revoked access in place, so it fails the sign-in.
	if err := applyGroupMappings(ctx, h.pool, id.userID, claims.Groups); err != nil {
		return id, provisionError(err)
	}
	if h.disablePersonalOrgs {
		// Mappings may have added or removed the membership chosen above.
		id.orgID, err = h.firstOrgID(ctx, id.userID)
		if err != nil {
			return id, provisionError(err)
		}
	}
	return id, nil
}

func provisionError(err error) error {
	var he *echo.HTTPError
	if errors.As(err, &he) {
		return he
	}
	slog.Error("oidc sign-in: provisioning failed", "err", err)
	return echo.NewHTTPError(http.StatusInternalServerError, "failed to provision user")
}

// resolveEmail returns the account email for an identity. A known identity keeps
// its account even if the address changed at the provider; an unknown one may
// not take over an account already bound to another subject of the same issuer.
func (h *Handler) resolveEmail(ctx context.Context, issuer, subject, email string) (string, error) {
	var stored string
	err := h.pool.QueryRow(ctx,
		`SELECT email FROM users WHERE oidc_issuer = $1 AND oidc_subject = $2`,
		issuer, subject).Scan(&stored)
	if err == nil {
		return stored, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return "", err
	}
	var taken bool
	if err := h.pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM users WHERE email = $1 AND oidc_issuer = $2 AND oidc_subject <> $3)
	`, email, issuer, subject).Scan(&taken); err != nil {
		return "", err
	}
	if taken {
		slog.Warn("oidc sign-in rejected: account is linked to another subject", "email", email, "subject", subject)
		return "", errIdentityMismatch
	}
	return email, nil
}

// bindIdentity records which provider account the user signs in with. It
// rebinds only when the issuer has changed.
func (h *Handler) bindIdentity(ctx context.Context, userID, issuer, subject string) error {
	tag, err := h.pool.Exec(ctx, `
		UPDATE users SET oidc_issuer = $2, oidc_subject = $3
		WHERE id = $1 AND (oidc_subject IS NULL OR oidc_issuer <> $2 OR oidc_subject = $3)
	`, userID, issuer, subject)
	if err != nil {
		return err
	}
	if tag.RowsAffected() == 0 {
		return errIdentityMismatch
	}
	return nil
}

// firstOrgID returns the user's oldest membership, or "" if there is none.
func (h *Handler) firstOrgID(ctx context.Context, userID string) (string, error) {
	var orgID string
	err := h.pool.QueryRow(ctx,
		`SELECT org_id FROM organization_members WHERE user_id = $1 ORDER BY joined_at LIMIT 1`,
		userID).Scan(&orgID)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return orgID, err
}
