// SPDX-License-Identifier: AGPL-3.0-or-later

package pulumistate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"

	"github.com/jackc/pgx/v5"
	"github.com/labstack/echo/v4"
	"github.com/ponack/crucible-iap/internal/audit"
)

// Pulumi marks a secret value with this key and signature in exports.
const secretSigKey = "4dabf18193072939515e22adb298388d"

// adminRoles reports whether the caller is an org admin and whether they are an
// instance admin belonging to the org. Service accounts are never the latter.
func (h *ControlHandler) adminRoles(ctx context.Context, op operator, saRole string) (admin, instance bool, err error) {
	if op.serviceAccount != "" {
		return saRole == "admin", false, nil
	}
	err = h.pool.QueryRow(ctx, `
		SELECT om.role = 'admin', u.is_instance_admin
		FROM organization_members om JOIN users u ON u.id = om.user_id
		WHERE om.org_id = $1 AND om.user_id = $2
	`, op.orgID, op.actorID).Scan(&admin, &instance)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, false, nil
	}
	return admin, instance, err
}

// authorizeTransfer limits whole-state and backend actions to admins: a
// checkpoint carries every output.
func (h *ControlHandler) authorizeTransfer(c echo.Context) (operator, error) {
	op, saRole, err := h.stackOperator(c)
	if err != nil {
		return op, err
	}
	admin, instance, err := h.adminRoles(c.Request().Context(), op, saRole)
	if err != nil {
		return op, controlError("check transfer permission", err)
	}
	if !admin && !instance {
		return op, echo.NewHTTPError(http.StatusForbidden, "admin access required")
	}
	return op, nil
}

// Download returns the current checkpoint as a `pulumi stack export` file. The
// audit entry commits before any byte is sent.
func (h *ControlHandler) Download(c echo.Context) error {
	op, err := h.authorizeTransfer(c)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	tx, err := h.pool.Begin(ctx)
	if err != nil {
		return controlError("begin", err)
	}
	defer tx.Rollback(ctx)
	var revision int64
	var compressed []byte
	err = tx.QueryRow(ctx, `
		SELECT revision, deployment FROM pulumi_states WHERE stack_id = $1 AND org_id = $2 AND revision > 0
	`, op.stackID, op.orgID).Scan(&revision, &compressed)
	if errors.Is(err, pgx.ErrNoRows) {
		return echo.NewHTTPError(http.StatusNotFound, "no checkpoint to download")
	}
	if err != nil {
		return controlError("read checkpoint", err)
	}
	raw, err := decompressDeployment(compressed)
	if err != nil {
		return controlError("decode checkpoint", err)
	}
	eventID, err := h.appendAudit(ctx, tx, op.event("pulumi.state.downloaded", c.RealIP(),
		map[string]any{"revision": revision}))
	if err != nil {
		return controlError("audit download", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return controlError("commit", err)
	}
	audit.Deliver(ctx, eventID, op.orgID)
	c.Response().Header().Set(echo.HeaderCacheControl, "no-store")
	c.Response().Header().Set(echo.HeaderContentDisposition,
		`attachment; filename="pulumi-stack-`+op.stackID+`.json"`)
	// Concatenate so the deployment bytes are not re-encoded.
	body := append(append([]byte(`{"version":3,"deployment":`), raw...), '}')
	return c.Blob(http.StatusOK, echo.MIMEApplicationJSON, body)
}

type upload struct {
	project, name      string
	compressed         []byte
	resources, pending int
}

func readUpload(c echo.Context) (upload, error) {
	up := upload{project: c.QueryParam("project"), name: c.QueryParam("name")}
	bad := func(msg string) (upload, error) { return up, echo.NewHTTPError(http.StatusBadRequest, msg) }
	if !isName(up.project) || !isName(up.name) {
		return bad("project and name are required")
	}
	if kind, _, err := mime.ParseMediaType(c.Request().Header.Get(echo.HeaderContentType)); err != nil || kind != echo.MIMEApplicationJSON {
		return up, echo.NewHTTPError(http.StatusUnsupportedMediaType, "send the export as application/json")
	}
	body, err := readBody(c)
	if errors.Is(err, errTooLarge) {
		return up, echo.NewHTTPError(http.StatusRequestEntityTooLarge, "export exceeds the size limit")
	}
	var envelope deploymentEnvelope
	if err != nil || json.Unmarshal(body, &envelope) != nil || envelope.Version != 3 {
		return bad("not a version 3 pulumi stack export")
	}
	up.resources, up.pending, err = validateDeployment(envelope.Deployment, up.project, up.name)
	if err != nil {
		return bad("export does not match this project and stack name, or uses an unsupported format or secrets provider")
	}
	if err := checkSecrets(envelope.Deployment, up.resources); err != nil {
		return bad(err.Error())
	}
	if up.compressed, err = compressDeployment(envelope.Deployment); err != nil {
		return up, controlError("compress upload", err)
	}
	return up, nil
}

// checkSecrets refuses decrypted secrets and requires the passphrase provider
// whenever there is something it must be able to decrypt.
func checkSecrets(raw json.RawMessage, resources int) error {
	var deployment map[string]any
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if err := d.Decode(&deployment); err != nil && !errors.Is(err, io.EOF) {
		return errors.New("invalid export")
	}
	sealed, plain := countSecrets(deployment)
	switch {
	case plain > 0:
		return errors.New("export contains plaintext secrets; export again without --show-secrets")
	case (sealed > 0 || resources > 0) && deployment["secrets_providers"] == nil:
		return errors.New("export has no passphrase secrets provider")
	}
	return nil
}

func countSecrets(v any) (sealed, plain int) {
	var children []any
	switch t := v.(type) {
	case []any:
		children = t
	case map[string]any:
		if _, secret := t[secretSigKey]; secret {
			if _, ok := t["ciphertext"].(string); ok && t["plaintext"] == nil {
				return 1, 0
			}
			return 0, 1
		}
		for _, child := range t {
			children = append(children, child)
		}
	}
	for _, child := range children {
		s, p := countSecrets(child)
		sealed, plain = sealed+s, plain+p
	}
	return sealed, plain
}

// Upload stores an export for a stack that has no checkpoint yet. It never
// replaces one.
func (h *ControlHandler) Upload(c echo.Context) error {
	op, err := h.authorizeTransfer(c)
	if err != nil {
		return err
	}
	up, err := readUpload(c)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	tx, err := h.pool.Begin(ctx)
	if err != nil {
		return controlError("begin", err)
	}
	defer tx.Rollback(ctx)
	eventID, err := h.storeUpload(ctx, tx, op, up, c.RealIP())
	if err != nil {
		var httpErr *echo.HTTPError
		if errors.As(err, &httpErr) {
			return httpErr
		}
		return controlError("store upload", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return controlError("commit", err)
	}
	audit.Deliver(ctx, eventID, op.orgID)
	return c.NoContent(http.StatusNoContent)
}

// checkUploadTarget allows only no state, or an initialized row nothing has
// written to. The caller holds the stack lock.
func checkUploadTarget(ctx context.Context, tx pgx.Tx, stackID string, up upload) error {
	refuse := func(msg string) error { return echo.NewHTTPError(http.StatusConflict, msg) }
	var untouched bool
	err := tx.QueryRow(ctx, `
		SELECT revision = 0 AND resource_count = 0 AND pending_ops = 0 AND invalid_checkpoint_at IS NULL
		       AND project = $2 AND name = $3
		FROM pulumi_states WHERE stack_id = $1 FOR UPDATE
	`, stackID, up.project, up.name).Scan(&untouched)
	if err == nil && !untouched {
		return refuse("this stack already has a checkpoint")
	}
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if err := stateBusy(ctx, tx, stackID); errors.Is(err, ErrStateBusy) {
		return refuse(err.Error())
	} else if err != nil {
		return err
	}
	var conflict bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM pulumi_adoption_requests WHERE stack_id = $1
		         AND resolved_at IS NULL AND outcome <> 'missing_history')
	`, stackID).Scan(&conflict); err != nil {
		return err
	}
	if conflict {
		return refuse("this stack has old Pulumi state awaiting review; resolve that first")
	}
	return nil
}

func (h *ControlHandler) storeUpload(ctx context.Context, tx pgx.Tx, op operator, up upload, ip string) (int64, error) {
	if err := lockStack(ctx, tx, op.stackID); err != nil {
		return 0, err
	}
	if err := checkUploadTarget(ctx, tx, op.stackID, up); err != nil {
		return 0, err
	}
	var revision int64
	if err := tx.QueryRow(ctx, `
		INSERT INTO pulumi_states (stack_id, former_stack_id, org_id, project, name, deployment, revision,
		                           resource_count, pending_ops, source)
		VALUES ($1, $1, $2, $3, $4, $5, 1, $6, $7, 'uploaded')
		ON CONFLICT (stack_id) DO UPDATE SET deployment = EXCLUDED.deployment, revision = 1,
			resource_count = EXCLUDED.resource_count, pending_ops = EXCLUDED.pending_ops,
			source = 'uploaded', updated_at = now()
		RETURNING revision
	`, op.stackID, op.orgID, up.project, up.name, up.compressed, up.resources, up.pending).Scan(&revision); err != nil {
		return 0, err
	}
	// A missing-history review is answered by supplying the state.
	if err := dismissReviews(ctx, tx, op.stackID); err != nil {
		return 0, err
	}
	return h.appendAudit(ctx, tx, op.event("pulumi.state.uploaded", ip,
		map[string]any{"revision": revision, "resources": up.resources, "pending": up.pending}))
}
