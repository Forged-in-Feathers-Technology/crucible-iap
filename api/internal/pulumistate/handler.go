// SPDX-License-Identifier: AGPL-3.0-or-later

// Package pulumistate implements the Pulumi CLI protocol for a single
// Crucible-managed stack.
package pulumistate

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/labstack/echo/v4"
	"github.com/labstack/echo/v4/middleware"
)

const (
	RoutePrefix  = "/api/v1/pulumi"
	maxBodyBytes = 64 << 20
	updateKey    = "crucible.pulumi.update"
	orgKey       = "crucible.pulumi.org"
)

var (
	validName   = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,100}$`)
	errTooLarge = errors.New("request body too large")
	errBadBody  = errors.New("invalid request body")
)

type Handler struct {
	store     Store
	secretKey string
	legacy    *LegacyAdopter
}

func NewHandler(pool *pgxpool.Pool, secretKey string, legacy *LegacyAdopter) *Handler {
	return &Handler{store: Store{pool: pool}, secretKey: secretKey, legacy: legacy}
}

// RateLimiter limits the stack protocol separately from user API traffic.
func RateLimiter() echo.MiddlewareFunc {
	return middleware.RateLimiterWithConfig(middleware.RateLimiterConfig{
		Store: middleware.NewRateLimiterMemoryStoreWithConfig(middleware.RateLimiterMemoryStoreConfig{
			Rate: 1000, Burst: 2000, ExpiresIn: 3 * time.Minute,
		}),
		DenyHandler: func(c echo.Context, _ string, _ error) error {
			return pulumiError(c, http.StatusTooManyRequests, "rate limit exceeded")
		},
		ErrorHandler: func(c echo.Context, _ error) error {
			return pulumiError(c, http.StatusTooManyRequests, "rate limit exceeded")
		},
	})
}

func (h *Handler) Register(g *echo.Group) {
	token := TokenAuth(h.secretKey)
	s := "/api/stacks/:owner/:project/:stack"
	u := s + "/:kind/:updateID"
	g.GET("/api/user", h.user, token, h.authorizeJob)
	g.GET("/api/capabilities", h.capabilities, token, h.authorizeJob)
	g.POST("/api/stacks/:owner/:project", h.createStack, token, validateNames, h.authorizeJob)
	g.GET(s, h.getStack, token, validateNames, h.authorizeJob)
	g.GET(s+"/export", h.export, token, validateNames, h.authorizeJob)
	g.POST(s+"/:kind", h.createUpdate, token, validateNames, validateUpdateRoute, h.authorizeJob)
	g.POST(u, h.startUpdate, token, validateNames, validateUpdateRoute, h.authorizeJob)
	g.PATCH(u+"/checkpoint", h.checkpoint, validateNames, validateUpdateRoute, h.authorizeLease)
	g.POST(u+"/events/batch", h.events, validateNames, validateUpdateRoute, h.authorizeLease)
	g.POST(u+"/events", h.events, validateNames, validateUpdateRoute, h.authorizeLease)
	g.POST(u+"/complete", h.complete, validateNames, validateUpdateRoute, h.authorizeLease)
	g.POST(u+"/renew_lease", h.renew, validateNames, validateUpdateRoute, h.authorizeLease)

	// A protocol-specific catch-all keeps even unsupported methods in the
	// CLI's response format rather than the browser API's response format.
	g.Any("", refused)
	g.Any("/*", refused)
	g.RouteNotFound("/*", refused)
}

func pulumiError(c echo.Context, code int, message string) error {
	return c.JSON(code, struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	}{code, "crucible: " + message})
}

func refused(c echo.Context) error {
	// The router can fold a missing stack name into this fallback.
	path := strings.TrimPrefix(c.Request().URL.EscapedPath(), RoutePrefix)
	if stackPath, ok := strings.CutPrefix(path, "/api/stacks/"); ok {
		parts := strings.SplitN(stackPath, "/", 4)
		if len(parts) >= 3 && (!isName(parts[1]) || !isName(parts[2])) {
			return pulumiError(c, http.StatusBadRequest, "invalid project or stack name")
		}
	}
	return pulumiError(c, http.StatusNotFound, "unsupported Pulumi operation")
}

func internal(c echo.Context, action string) error {
	// Database errors can quote values from a malformed request. Keep these
	// logs limited to a server-authored operation name.
	slog.Error("Pulumi state request failed", "action", action)
	return pulumiError(c, http.StatusInternalServerError, "internal error")
}

func validateNames(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		if !isName(c.Param("project")) || (strings.Contains(c.Path(), "/:stack") && !isName(c.Param("stack"))) {
			return pulumiError(c, http.StatusBadRequest, "invalid project or stack name")
		}
		return next(c)
	}
}

func isName(name string) bool {
	return name != "." && name != ".." && validName.MatchString(name)
}

func validateUpdateRoute(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		switch c.Param("kind") {
		case "preview", "update", "destroy":
		default:
			return refused(c)
		}
		if id := c.Param("updateID"); id != "" {
			if _, err := uuid.Parse(id); err != nil {
				return refused(c)
			}
		}
		return next(c)
	}
}

func (h *Handler) authorizeJob(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		org, err := h.store.orgForJob(c.Request().Context(), jobClaims(c))
		if errors.Is(err, ErrNotFound) {
			return pulumiError(c, http.StatusUnauthorized, "invalid run token")
		}
		if err != nil {
			return internal(c, "authorize job")
		}
		c.Set(orgKey, org)
		return next(c)
	}
}

func (h *Handler) authorizeLease(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		raw, ok := strings.CutPrefix(c.Request().Header.Get(echo.HeaderAuthorization), "update-token ")
		if !ok || len(raw) != 64 {
			return pulumiError(c, http.StatusUnauthorized, "invalid update token")
		}
		u, err := h.store.UpdateByToken(c.Request().Context(), raw)
		if errors.Is(err, ErrNotFound) {
			return pulumiError(c, http.StatusUnauthorized, "invalid update token")
		}
		if err != nil {
			return stateError(c, err)
		}
		if u.ID != c.Param("updateID") || !matchesUpdatePath(u, c.Param("kind")) {
			return refused(c)
		}
		if _, err := h.namedState(c, u.StackID); err != nil {
			return stateError(c, err)
		}
		c.Set(updateKey, u)
		return next(c)
	}
}

// Preview and destroy use their named route for creation. The CLI uses
// the canonical update route thereafter, including for their lease calls.
func matchesUpdatePath(u Update, kind string) bool {
	return kind == "update" || kind == u.Kind
}

func (h *Handler) namedState(c echo.Context, stackID string) (State, error) {
	state, err := h.store.Get(c.Request().Context(), stackID)
	if err == nil && (state.Project != c.Param("project") || state.Name != c.Param("stack")) {
		return State{}, ErrNotFound
	}
	return state, err
}

func stateError(c echo.Context, err error) error {
	var gate *gateError
	var decision *legacyDecision
	switch {
	case errors.As(err, &decision):
		return pulumiError(c, decision.status(), decision.Error())
	case errors.As(err, &gate):
		return pulumiError(c, gate.code, gate.msg)
	case errors.Is(err, ErrNotFound):
		return pulumiError(c, http.StatusNotFound, "stack not found")
	case errors.Is(err, ErrInvalidDeployment):
		return pulumiError(c, http.StatusBadRequest, err.Error())
	case errors.Is(err, ErrInvalidCheckpoint), errors.Is(err, ErrLeaseUnavailable), errors.Is(err, ErrDifferentStackIdentity):
		return pulumiError(c, http.StatusConflict, err.Error())
	default:
		return internal(c, "state operation")
	}
}

func readBody(c echo.Context) ([]byte, error) {
	req := c.Request()
	if req.ContentLength > maxBodyBytes {
		return nil, errTooLarge
	}
	limit := &io.LimitedReader{R: req.Body, N: maxBodyBytes + 1}
	var source io.Reader = limit
	switch req.Header.Get(echo.HeaderContentEncoding) {
	case "", "identity":
	case "gzip":
		r, err := gzip.NewReader(limit)
		if err != nil {
			return nil, errBadBody
		}
		defer r.Close()
		source = r
	default:
		return nil, errBadBody
	}
	b, err := io.ReadAll(io.LimitReader(source, maxBodyBytes+1))
	if len(b) > maxBodyBytes || limit.N == 0 {
		return nil, errTooLarge
	}
	if err != nil {
		return nil, errBadBody
	}
	return b, nil
}

func bodyError(c echo.Context, err error) error {
	if errors.Is(err, errTooLarge) {
		return pulumiError(c, http.StatusRequestEntityTooLarge, err.Error())
	}
	return pulumiError(c, http.StatusBadRequest, errBadBody.Error())
}

func decodeBody(c echo.Context, out any) error {
	body, err := readBody(c)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(body, out); err != nil {
		return errBadBody
	}
	return nil
}

func (h *Handler) user(c echo.Context) error {
	return c.JSON(http.StatusOK, map[string]any{
		"githubLogin": "crucible", "name": "crucible", "organizations": []string{},
	})
}

func (h *Handler) capabilities(c echo.Context) error {
	return c.JSON(http.StatusOK, map[string]any{"capabilities": []string{}})
}

type deploymentEnvelope struct {
	Version    int             `json:"version"`
	Deployment json.RawMessage `json:"deployment"`
}

func (h *Handler) createStack(c echo.Context) error {
	var in struct {
		Name  string              `json:"stackName"`
		State *deploymentEnvelope `json:"state"`
	}
	if err := decodeBody(c, &in); err != nil {
		return bodyError(c, err)
	}
	if !isName(in.Name) {
		return pulumiError(c, http.StatusBadRequest, "invalid project or stack name")
	}
	initial, err := initialDeployment(in.State)
	if err != nil {
		return stateError(c, err)
	}
	_, err = h.legacy.resolveStack(c.Request().Context(), jobClaims(c), c.Get(orgKey).(string),
		c.Param("project"), in.Name, true, initial)
	if errors.Is(err, ErrExists) {
		return pulumiError(c, http.StatusConflict, "stack already exists")
	}
	if err != nil {
		return stateError(c, err)
	}
	return c.JSON(http.StatusOK, struct{}{})
}

func initialDeployment(state *deploymentEnvelope) (json.RawMessage, error) {
	if state == nil {
		return nil, nil
	}
	if state.Version != 3 || len(state.Deployment) > 4096 {
		return nil, ErrInvalidDeployment
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(state.Deployment, &fields); err != nil || fields == nil {
		return nil, ErrInvalidDeployment
	}
	for key, value := range fields {
		switch key {
		case "resources", "pending_operations":
			var items []json.RawMessage
			if json.Unmarshal(value, &items) != nil || len(items) != 0 {
				return nil, ErrInvalidDeployment
			}
		case "manifest", "metadata":
			// These are not needed for the initial passphrase-only snapshot.
			delete(fields, key)
		case "secrets_providers":
			provider, err := initialProvider(value)
			if err != nil {
				return nil, err
			}
			fields[key] = provider
		default:
			return nil, ErrInvalidDeployment
		}
	}
	// The CLI expects a deployment manifest even before the first checkpoint.
	fields["manifest"] = json.RawMessage("{}")
	return json.Marshal(fields)
}

func initialProvider(raw json.RawMessage) (json.RawMessage, error) {
	var p struct {
		Type  string `json:"type"`
		State struct {
			Salt string `json:"salt"`
		} `json:"state"`
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&p) != nil || p.Type != "passphrase" || p.State.Salt == "" || len(p.State.Salt) > 512 {
		return nil, ErrInvalidDeployment
	}
	return raw, nil
}

func (h *Handler) getStack(c echo.Context) error {
	s, err := h.legacy.resolveStack(c.Request().Context(), jobClaims(c), c.Get(orgKey).(string),
		c.Param("project"), c.Param("stack"), false, nil)
	if err != nil {
		return stateError(c, err)
	}
	return c.JSON(http.StatusOK, map[string]any{
		"orgName": c.Param("owner"), "projectName": s.Project, "stackName": s.Name,
		"version": s.Revision, "tags": map[string]string{}, "activeUpdate": "",
	})
}

func (h *Handler) export(c echo.Context) error {
	job := jobClaims(c)
	ctx := c.Request().Context()
	var raw json.RawMessage
	var err error
	if job.Phase != "apply" {
		raw, err = h.store.readPreview(ctx, job, c.Param("project"), c.Param("stack"))
	} else if _, err = h.namedState(c, job.StackID); err == nil {
		raw, err = h.store.Export(ctx, job.StackID)
	}
	if err != nil {
		return stateError(c, err)
	}
	// JSON marshaling can compact or escape RawMessage. Keep the deployment
	// bytes intact so an export is faithful to the last accepted checkpoint.
	out := append([]byte(`{"version":3,"deployment":`), raw...)
	return c.JSONBlob(http.StatusOK, append(out, '}'))
}

func (h *Handler) createUpdate(c echo.Context) error {
	job := jobClaims(c)
	var body struct {
		Options struct {
			DryRun bool `json:"dryRun"`
		} `json:"options"`
	}
	if err := decodeBody(c, &body); err != nil {
		return bodyError(c, err)
	}
	kind := c.Param("kind")
	dry := kind == "preview" || body.Options.DryRun
	if !dry && job.Phase != "apply" {
		return stateError(c, errPreviewMutation)
	}
	id, err := h.store.CreateUpdate(c.Request().Context(), job, c.Param("project"), c.Param("stack"), kind, dry)
	if err != nil {
		return stateError(c, err)
	}
	return c.JSON(http.StatusOK, map[string]string{"updateID": id})
}

func (h *Handler) startUpdate(c echo.Context) error {
	job := jobClaims(c)
	if _, err := h.namedState(c, job.StackID); err != nil {
		return stateError(c, err)
	}
	ctx := c.Request().Context()
	u, err := h.store.GetUpdate(ctx, job.StackID, c.Param("updateID"))
	if err != nil {
		return stateError(c, err)
	}
	if u.RunID != job.RunID || !matchesUpdatePath(u, c.Param("kind")) {
		return refused(c)
	}
	if !u.DryRun && job.Phase != "apply" {
		return stateError(c, errPreviewMutation)
	}
	version, token, err := h.store.StartUpdate(ctx, job, c.Param("project"), c.Param("stack"), u)
	if err != nil {
		return stateError(c, err)
	}
	return c.JSON(http.StatusOK, map[string]any{"version": version, "token": token})
}

func (h *Handler) checkpoint(c echo.Context) error {
	var in struct {
		deploymentEnvelope
		IsInvalid bool `json:"isInvalid"`
	}
	if err := decodeBody(c, &in); err != nil {
		return bodyError(c, err)
	}
	if in.Version != 3 {
		return stateError(c, ErrInvalidDeployment)
	}
	ctx := c.Request().Context()
	u := c.Get(updateKey).(Update)
	if in.IsInvalid {
		if err := h.store.updateCheckpoint(ctx, u, nil, 0, 0, true); err != nil {
			return stateError(c, err)
		}
		return stateError(c, ErrInvalidCheckpoint)
	}
	if err := h.store.WriteCheckpoint(ctx, u, in.Deployment); err != nil {
		return stateError(c, err)
	}
	return c.JSON(http.StatusOK, struct{}{})
}

func (h *Handler) events(c echo.Context) error {
	if _, err := readBody(c); err != nil {
		return bodyError(c, err)
	}
	return c.JSON(http.StatusOK, struct{}{})
}

func (h *Handler) complete(c echo.Context) error {
	var body struct {
		Status string `json:"status"`
	}
	if err := decodeBody(c, &body); err != nil {
		return bodyError(c, err)
	}
	switch body.Status {
	case "succeeded", "failed", "cancelled", "canceled":
	default:
		return bodyError(c, errBadBody)
	}
	if err := h.store.Complete(c.Request().Context(), c.Get(updateKey).(Update), body.Status); err != nil {
		return stateError(c, err)
	}
	return c.JSON(http.StatusOK, struct{}{})
}

func (h *Handler) renew(c echo.Context) error {
	var body struct {
		Duration int64 `json:"duration"`
	}
	if err := decodeBody(c, &body); err != nil {
		return bodyError(c, err)
	}
	if body.Duration <= 0 {
		return bodyError(c, errBadBody)
	}
	duration := time.Duration(min(body.Duration, int64(leaseDuration/time.Second))) * time.Second
	if err := h.store.Renew(c.Request().Context(), c.Get(updateKey).(Update), duration); err != nil {
		return stateError(c, err)
	}
	token := strings.TrimPrefix(c.Request().Header.Get(echo.HeaderAuthorization), "update-token ")
	return c.JSON(http.StatusOK, map[string]string{"token": token})
}
