// SPDX-License-Identifier: AGPL-3.0-or-later
// Implements the Terraform HTTP backend protocol.
// Spec: https://developer.hashicorp.com/terraform/language/backend/http
package state

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/labstack/echo/v4"
	"github.com/ponack/crucible-iap/internal/access"
	"github.com/ponack/crucible-iap/internal/audit"
	"github.com/ponack/crucible-iap/internal/auth"
	"github.com/ponack/crucible-iap/internal/envvars"
	"github.com/ponack/crucible-iap/internal/secretstore"
	"github.com/ponack/crucible-iap/internal/statebackend"
	"github.com/ponack/crucible-iap/internal/storage"
	"github.com/ponack/crucible-iap/internal/varsets"
	"github.com/ponack/crucible-iap/internal/vault"
)

type Handler struct {
	pool    *pgxpool.Pool
	storage *storage.Client
	vault   *vault.Vault
	reader  stateReader

	// liveFetch looks a resource up in AWS; nil uses Cloud Control. Tests replace it.
	liveFetch liveFetcher
}

type LockInfo struct {
	ID        string    `json:"ID"`
	Operation string    `json:"Operation"`
	Info      string    `json:"Info"`
	Who       string    `json:"Who"`
	Version   string    `json:"Version"`
	Created   time.Time `json:"Created"`
	Path      string    `json:"Path"`
}

func NewHandler(pool *pgxpool.Pool, s *storage.Client, v *vault.Vault) *Handler {
	return &Handler{pool: pool, storage: s, vault: v, reader: statebackend.NewReader(pool, s, v)}
}

// resolveBackend returns the external backend for a stack, or nil when none is
// configured (caller uses MinIO).
func (h *Handler) resolveBackend(ctx context.Context, stackID string) (statebackend.Backend, error) {
	b, err := statebackend.Resolve(ctx, h.pool, h.vault, stackID)
	if statebackend.IsNoOverride(err) {
		return nil, nil
	}
	return b, err
}

// stateReader is the guarded read path for state objects.
type stateReader interface {
	Read(ctx context.Context, stackID string) ([]byte, error)
}

// GET /api/v1/state/:stackID — fetch current state.
//
// Missing state for a stack with recorded history answers 409, never 404 or
// 204: the OpenTofu/Terraform HTTP backend treats both as empty state, and the
// next apply would recreate or orphan real infrastructure.
func (h *Handler) Get(c echo.Context) error {
	stackID := c.Param("stackID")
	ctx := c.Request().Context()

	data, err := h.reader.Read(ctx, stackID)
	if errors.Is(err, statebackend.ErrStateMissing) {
		return echo.NewHTTPError(http.StatusConflict, err.Error())
	}
	if err != nil {
		slog.Error("state: read failed", "stack_id", stackID, "err", err)
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to read state")
	}
	if data == nil {
		return c.NoContent(http.StatusNoContent)
	}
	return c.Blob(http.StatusOK, "application/json", data)
}

// StateResource is a single resource entry extracted from Terraform state.
type StateResource struct {
	Address       string `json:"address"`
	Type          string `json:"type"`
	Name          string `json:"name"`
	Module        string `json:"module,omitempty"`
	Mode          string `json:"mode"`
	InstanceCount int    `json:"instance_count"`
	// DisplayName is a human-readable name taken from the first instance's
	// attributes (name, then the Name tag, then id); empty when none is set.
	DisplayName string `json:"display_name"`
}

// requireStackRead enforces stack-level RBAC (internal/access) for the
// read-only state endpoints: once a stack has any stack_members row, only listed
// members and org admins may read it. Callers outside that set get the same 404
// as a stack that does not exist, matching the stack list and detail endpoints.
// Service-account tokens carry an org-level role and skip the per-stack lookup,
// as the runs handlers do.
func requireStackRead(c echo.Context, pool *pgxpool.Pool, stackID, orgID string) error {
	if saRole, ok := c.Get("saRole").(string); ok && saRole != "" {
		return nil
	}
	userID, _ := c.Get("userID").(string)
	role, err := access.StackRole(c.Request().Context(), pool, stackID, userID, orgID)
	if err != nil || role == "" {
		return echo.NewHTTPError(http.StatusNotFound, "stack not found")
	}
	return nil
}

// ListResources parses the current state and returns the resource list.
// GET /api/v1/stacks/:id/state/resources — JWT auth; org member with access to the stack.
func (h *Handler) ListResources(c echo.Context) error {
	stackID := c.Param("id")
	orgID := c.Get("orgID").(string)
	ctx := c.Request().Context()

	var exists bool
	if err := h.pool.QueryRow(ctx, `
		SELECT EXISTS(SELECT 1 FROM stacks WHERE id = $1 AND org_id = $2)
	`, stackID, orgID).Scan(&exists); err != nil || !exists {
		return echo.NewHTTPError(http.StatusNotFound, "stack not found")
	}

	if err := requireStackRead(c, h.pool, stackID, orgID); err != nil {
		return err
	}

	// Same guarded read as runs (D-05, D-06): missing state with recorded history
	// is a 409 the UI shows as "state missing", never an empty resource list.
	data, err := h.reader.Read(ctx, stackID)
	if errors.Is(err, statebackend.ErrStateMissing) {
		return echo.NewHTTPError(http.StatusConflict, err.Error())
	}
	if err != nil {
		slog.Error("state: list resources read failed", "stack_id", stackID, "err", err)
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to read state")
	}
	if data == nil {
		return c.JSON(http.StatusOK, []StateResource{})
	}

	var raw struct {
		Resources []struct {
			Module    string `json:"module"`
			Mode      string `json:"mode"`
			Type      string `json:"type"`
			Name      string `json:"name"`
			Instances []any  `json:"instances"`
		} `json:"resources"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to parse state")
	}

	out := make([]StateResource, 0, len(raw.Resources))
	for _, r := range raw.Resources {
		out = append(out, StateResource{
			Address:       resourceAddress(r.Module, r.Type, r.Name),
			Type:          r.Type,
			Name:          r.Name,
			Module:        r.Module,
			Mode:          r.Mode,
			InstanceCount: len(r.Instances),
			DisplayName:   displayName(r.Instances),
		})
	}
	return c.JSON(http.StatusOK, out)
}

// ListOutputs returns the state's root outputs; outputs Terraform marked
// sensitive come back as "(sensitive)".
// GET /api/v1/stacks/:id/state/outputs — JWT auth; org member with access to the stack.
func (h *Handler) ListOutputs(c echo.Context) error {
	stackID := c.Param("id")
	orgID := c.Get("orgID").(string)
	ctx := c.Request().Context()

	var exists bool
	if err := h.pool.QueryRow(ctx, `
		SELECT EXISTS(SELECT 1 FROM stacks WHERE id = $1 AND org_id = $2)
	`, stackID, orgID).Scan(&exists); err != nil || !exists {
		return echo.NewHTTPError(http.StatusNotFound, "stack not found")
	}

	if err := requireStackRead(c, h.pool, stackID, orgID); err != nil {
		return err
	}

	data, err := h.reader.Read(ctx, stackID)
	if errors.Is(err, statebackend.ErrStateMissing) {
		return echo.NewHTTPError(http.StatusConflict, err.Error())
	}
	if err != nil {
		slog.Error("state: list outputs read failed", "stack_id", stackID, "err", err)
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to read state")
	}
	if data == nil {
		return c.JSON(http.StatusOK, []StateOutput{})
	}

	out, err := extractOutputs(data)
	if err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to parse state")
	}
	return c.JSON(http.StatusOK, out)
}

// GetResource returns one resource from the current state as JSON: every
// instance with its attributes. Attributes Terraform marked sensitive are
// replaced with "(sensitive)" and the provider-private blob is dropped. Values
// a provider did not mark sensitive are returned as stored.
// GET /api/v1/stacks/:id/state/resource?address=<address>[&mode=managed|data]
// — JWT auth; org member with access to the stack.
func (h *Handler) GetResource(c echo.Context) error {
	stackID := c.Param("id")
	orgID := c.Get("orgID").(string)
	ctx := c.Request().Context()

	address := c.QueryParam("address")
	if address == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "address is required")
	}

	var exists bool
	if err := h.pool.QueryRow(ctx, `
		SELECT EXISTS(SELECT 1 FROM stacks WHERE id = $1 AND org_id = $2)
	`, stackID, orgID).Scan(&exists); err != nil || !exists {
		return echo.NewHTTPError(http.StatusNotFound, "stack not found")
	}

	if err := requireStackRead(c, h.pool, stackID, orgID); err != nil {
		return err
	}

	data, err := h.reader.Read(ctx, stackID)
	if errors.Is(err, statebackend.ErrStateMissing) {
		return echo.NewHTTPError(http.StatusConflict, err.Error())
	}
	if err != nil {
		slog.Error("state: get resource read failed", "stack_id", stackID, "err", err)
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to read state")
	}
	if data == nil {
		return echo.NewHTTPError(http.StatusNotFound, "resource not found")
	}

	res, err := findResource(data, address, c.QueryParam("mode"))
	if errors.Is(err, errResourceNotFound) {
		return echo.NewHTTPError(http.StatusNotFound, "resource not found")
	}
	if err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to parse state")
	}
	return c.JSON(http.StatusOK, res)
}

// requireStackRole is requireStackRead restricted to the listed stack roles.
// Service-account tokens (saRole) are checked against the same list.
func requireStackRole(c echo.Context, pool *pgxpool.Pool, stackID, orgID string, allowed ...string) error {
	role, _ := c.Get("saRole").(string)
	if role == "" {
		userID, _ := c.Get("userID").(string)
		var err error
		role, err = access.StackRole(c.Request().Context(), pool, stackID, userID, orgID)
		if err != nil || role == "" {
			return echo.NewHTTPError(http.StatusNotFound, "stack not found")
		}
	}
	for _, a := range allowed {
		if role == a {
			return nil
		}
	}
	return echo.NewHTTPError(http.StatusForbidden, "requires stack role: "+strings.Join(allowed, " or "))
}

// GET /api/v1/stacks/:id/state/resource/live?address=<address>[&mode=][&index=]
// Fetches the resource from AWS (Cloud Control GetResource) using the stack's
// AWS credentials. Requires stack role admin or approver, because it makes
// calls with the stack's credentials.
func (h *Handler) GetLiveResource(c echo.Context) error {
	stackID := c.Param("id")
	orgID := c.Get("orgID").(string)
	ctx := c.Request().Context()

	address := c.QueryParam("address")
	if address == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "address is required")
	}

	var exists bool
	if err := h.pool.QueryRow(ctx, `
		SELECT EXISTS(SELECT 1 FROM stacks WHERE id = $1 AND org_id = $2)
	`, stackID, orgID).Scan(&exists); err != nil || !exists {
		return echo.NewHTTPError(http.StatusNotFound, "stack not found")
	}
	if err := requireStackRole(c, h.pool, stackID, orgID, "admin", "approver"); err != nil {
		return err
	}

	cfnType, id, err := h.liveResourceIdentity(ctx, stackID, address, c.QueryParam("mode"), c.QueryParam("index"))
	if err != nil {
		return err
	}

	// Same sources and precedence a run gets: external secret store, then
	// variable sets, then the stack's own env vars (last wins).
	storeEnv, err := secretstore.LoadForStack(ctx, h.pool, h.vault, stackID)
	if err != nil {
		slog.Warn("state: live resource: external secret store unavailable", "stack_id", stackID, "err", err)
	}
	varSetEnv, err := varsets.LoadForStack(ctx, h.pool, h.vault, stackID)
	if err != nil {
		slog.Warn("state: live resource: variable sets unavailable", "stack_id", stackID, "err", err)
	}
	builtinEnv, err := envvars.LoadForStack(ctx, h.pool, h.vault, stackID)
	if err != nil {
		slog.Error("state: live resource env load failed", "stack_id", stackID, "err", err)
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to load stack credentials")
	}
	env := append(append(storeEnv, varSetEnv...), builtinEnv...)
	creds, region, err := awsFromEnv(env)
	if err != nil {
		return echo.NewHTTPError(http.StatusUnprocessableEntity, err.Error())
	}

	fetch := h.liveFetch
	if fetch == nil {
		fetch = cloudControlGet
	}
	props, err := fetch(ctx, creds, region, cfnType, id)
	var apiErr *awsAPIError
	switch {
	case errors.As(err, &apiErr) && apiErr.Code == "ResourceNotFoundException":
		return echo.NewHTTPError(http.StatusNotFound, "AWS reports the resource does not exist: "+id)
	case errors.As(err, &apiErr):
		slog.Warn("state: live resource AWS error", "stack_id", stackID, "type", cfnType, "code", apiErr.Code)
		return echo.NewHTTPError(http.StatusBadGateway, "AWS: "+apiErr.Error())
	case err != nil:
		slog.Error("state: live resource fetch failed", "stack_id", stackID, "type", cfnType, "err", err)
		return echo.NewHTTPError(http.StatusBadGateway, "failed to reach AWS")
	}
	return c.JSONBlob(http.StatusOK, props)
}

func (h *Handler) liveResourceIdentity(ctx context.Context, stackID, address, mode, index string) (string, string, error) {
	data, err := h.reader.Read(ctx, stackID)
	if errors.Is(err, statebackend.ErrStateMissing) {
		return "", "", echo.NewHTTPError(http.StatusConflict, err.Error())
	}
	if err != nil {
		slog.Error("state: live resource read failed", "stack_id", stackID, "err", err)
		return "", "", echo.NewHTTPError(http.StatusInternalServerError, "failed to read state")
	}
	if data == nil {
		return "", "", echo.NewHTTPError(http.StatusNotFound, "resource not found")
	}

	rtype, id, err := resourceIdentity(data, address, mode, index)
	switch {
	case errors.Is(err, errResourceNotFound):
		return "", "", echo.NewHTTPError(http.StatusNotFound, "resource not found")
	case errors.Is(err, errLiveNoIdentifier):
		return "", "", echo.NewHTTPError(http.StatusUnprocessableEntity, err.Error())
	case err != nil:
		return "", "", echo.NewHTTPError(http.StatusInternalServerError, "failed to parse state")
	}
	cfnType, ok := cloudControlTypes[rtype]
	if !ok {
		return "", "", echo.NewHTTPError(http.StatusUnprocessableEntity, errLiveUnsupportedType.Error()+": "+rtype)
	}
	return cfnType, id, nil
}

// POST /api/v1/state/:stackID — update state (caller must hold the lock)
func (h *Handler) Update(c echo.Context) error {
	stackID := c.Param("stackID")
	lockID := c.QueryParam("ID")
	ctx := c.Request().Context()

	if err := h.assertLockHolder(ctx, stackID, lockID); err != nil {
		return echo.NewHTTPError(http.StatusConflict, "lock ID mismatch")
	}

	body, err := io.ReadAll(c.Request().Body)
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}

	if err := h.putState(ctx, stackID, body); err != nil {
		slog.Error("state: write failed", "stack_id", stackID, "err", err)
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to write state")
	}
	// A real write ends any audited purge: the guard is armed again.
	if err := statebackend.ClearPurgeMarker(ctx, h.pool, stackID); err != nil {
		slog.Error("state: clear purge marker failed", "stack_id", stackID, "err", err)
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to record state write")
	}
	go h.snapshotVersion(context.Background(), stackID, body)
	return c.NoContent(http.StatusOK)
}

// putState writes the state object to the stack's external backend, or MinIO.
func (h *Handler) putState(ctx context.Context, stackID string, body []byte) error {
	b, err := h.resolveBackend(ctx, stackID)
	if err != nil {
		return err
	}
	if b != nil {
		return b.PutState(ctx, stackID, body)
	}
	return h.storage.PutState(ctx, stackID, bytes.NewReader(body), int64(len(body)))
}

// deleteState removes the state object and reports which backend held it.
func (h *Handler) deleteState(ctx context.Context, stackID string) (backend string, err error) {
	b, err := h.resolveBackend(ctx, stackID)
	if err != nil {
		return "", err
	}
	if b != nil {
		return "external", b.DeleteState(ctx, stackID)
	}
	return "minio", h.storage.DeleteState(ctx, stackID)
}

// snapshotVersion writes a versioned copy of the state to MinIO and records
// it in state_versions. Called asynchronously so it never delays the HTTP response.
func (h *Handler) snapshotVersion(ctx context.Context, stackID string, body []byte) {
	var raw struct {
		Serial    int64 `json:"serial"`
		Resources []struct {
			Mode string `json:"mode"`
		} `json:"resources"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		slog.Warn("state snapshot: failed to parse state JSON", "stack_id", stackID, "err", err)
		return
	}
	managed := 0
	for _, r := range raw.Resources {
		if r.Mode == "managed" {
			managed++
		}
	}

	versionID := uuid.New().String()
	if err := h.storage.PutStateVersion(ctx, stackID, versionID, body); err != nil {
		slog.Warn("state snapshot: failed to write to storage", "stack_id", stackID, "err", err)
		return
	}

	var runID *string
	var rid string
	if err := h.pool.QueryRow(ctx, `
		SELECT id FROM runs
		WHERE stack_id = $1 AND status = 'applying'
		ORDER BY queued_at DESC LIMIT 1
	`, stackID).Scan(&rid); err == nil {
		runID = &rid
	}

	storageKey := stackID + "/versions/" + versionID + ".json"
	if _, err := h.pool.Exec(ctx, `
		INSERT INTO state_versions (id, stack_id, run_id, serial, storage_key, resource_count)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (stack_id, serial) DO NOTHING
	`, versionID, stackID, runID, raw.Serial, storageKey, managed); err != nil {
		slog.Warn("state snapshot: failed to insert record", "stack_id", stackID, "err", err)
	}
}

// purgeActor attributes a state purge to the credential BasicAuthMiddleware
// accepted: a runner job or a stack token (with its id).
func purgeActor(c echo.Context) (actorType, actorID string) {
	t, _ := c.Get(auth.StateActorTypeKey).(string)
	if t == "" {
		return "state_credential", ""
	}
	id, _ := c.Get(auth.StateActorIDKey).(string)
	return t, id
}

// DELETE /api/v1/state/:stackID — purge state.
//
// The purge is audited (D-07): the marker is written only after the object
// delete succeeded, so a failed delete never permits empty state, and a failed
// marker write leaves reads failing closed (409) until the delete is retried.
func (h *Handler) Delete(c echo.Context) error {
	stackID := c.Param("stackID")
	ctx := c.Request().Context()

	backend, err := h.deleteState(ctx, stackID)
	if err != nil {
		slog.Error("state: delete failed", "stack_id", stackID, "err", err)
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to delete state")
	}

	orgID, err := statebackend.MarkPurged(ctx, h.pool, stackID)
	if err != nil {
		slog.Error("state: purge marker failed", "stack_id", stackID, "err", err)
		return echo.NewHTTPError(http.StatusInternalServerError,
			"state deleted but the purge was not recorded; retry the delete")
	}

	actorType, actorID := purgeActor(c)
	auditCtx, _ := json.Marshal(map[string]string{"backend": backend})
	audit.Record(ctx, h.pool, audit.Event{
		ActorID:      actorID,
		ActorType:    actorType,
		Action:       "state.purged",
		ResourceType: "stack",
		ResourceID:   stackID,
		OrgID:        orgID,
		IPAddress:    c.RealIP(),
		Context:      auditCtx,
	})
	return c.NoContent(http.StatusOK)
}

// Lock — LOCK /api/v1/state/:stackID — acquire state lock
func (h *Handler) Lock(c echo.Context) error {
	stackID := c.Param("stackID")

	var info LockInfo
	if err := json.NewDecoder(c.Request().Body).Decode(&info); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	info.Created = time.Now()

	infoJSON, _ := json.Marshal(info)
	_, err := h.pool.Exec(c.Request().Context(), `
		INSERT INTO state_locks (stack_id, lock_id, operation, holder_info)
		VALUES ($1, $2, $3, $4)
	`, stackID, info.ID, info.Operation, infoJSON)
	if err != nil {
		// Unique violation — already locked; return existing lock info with 423
		var existing LockInfo
		_ = h.pool.QueryRow(c.Request().Context(), `
			SELECT holder_info FROM state_locks WHERE stack_id = $1
		`, stackID).Scan(&existing)
		return c.JSON(http.StatusLocked, existing)
	}
	return c.JSON(http.StatusOK, info)
}

// Unlock — UNLOCK /api/v1/state/:stackID — release state lock
func (h *Handler) Unlock(c echo.Context) error {
	stackID := c.Param("stackID")

	var info LockInfo
	if err := json.NewDecoder(c.Request().Body).Decode(&info); err != nil || info.ID == "" {
		// OpenTofu always sends a valid lock ID in the UNLOCK body. An empty or
		// unparseable body indicates a malformed request; reject it so callers
		// cannot clear an arbitrary stack lock without knowing the lock ID.
		return echo.NewHTTPError(http.StatusBadRequest, "lock ID is required")
	}

	tag, err := h.pool.Exec(c.Request().Context(), `
		DELETE FROM state_locks WHERE stack_id = $1 AND lock_id = $2
	`, stackID, info.ID)
	if err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, err.Error())
	}
	if tag.RowsAffected() == 0 {
		return echo.NewHTTPError(http.StatusConflict, "lock not found or ID mismatch")
	}
	return c.NoContent(http.StatusOK)
}

// ForceUnlock clears a stuck state lock for a stack.
// For emergency use when a runner container exited without releasing the lock
// (e.g. container killed mid-apply, network interruption during UNLOCK).
// DELETE /api/v1/stacks/:id/lock — admin role required.
func (h *Handler) ForceUnlock(c echo.Context) error {
	stackID := c.Param("id")
	orgID := c.Get("orgID").(string)
	userID, _ := c.Get("userID").(string)

	// Verify the stack belongs to this org.
	var exists bool
	if err := h.pool.QueryRow(c.Request().Context(), `
		SELECT EXISTS(SELECT 1 FROM stacks WHERE id = $1 AND org_id = $2)
	`, stackID, orgID).Scan(&exists); err != nil || !exists {
		return echo.NewHTTPError(http.StatusNotFound, "stack not found")
	}

	var lockID string
	err := h.pool.QueryRow(c.Request().Context(), `
		DELETE FROM state_locks WHERE stack_id = $1 RETURNING lock_id
	`, stackID).Scan(&lockID)
	if err == pgx.ErrNoRows {
		return echo.NewHTTPError(http.StatusNotFound, "no lock held on this stack")
	}
	if err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, err.Error())
	}

	audit.Record(c.Request().Context(), h.pool, audit.Event{
		ActorID:      userID,
		Action:       "stack.lock.force-unlocked",
		ResourceID:   stackID,
		ResourceType: "stack",
	})
	return c.JSON(http.StatusOK, map[string]string{"cleared_lock_id": lockID})
}

// StateVersion is one recorded state snapshot for a stack.
type StateVersion struct {
	ID            string    `json:"id"`
	RunID         *string   `json:"run_id,omitempty"`
	Serial        int64     `json:"serial"`
	ResourceCount int       `json:"resource_count"`
	CreatedAt     time.Time `json:"created_at"`
}

// StateDiff is the structured diff between two consecutive state versions.
type StateDiff struct {
	FromVersionID *string        `json:"from_version_id"`
	ToVersionID   string         `json:"to_version_id"`
	Added         []DiffEntry    `json:"added"`
	Removed       []DiffEntry    `json:"removed"`
	Changed       []ChangedEntry `json:"changed"`
}

// DiffEntry represents a resource that was purely added or removed.
type DiffEntry struct {
	Address       string `json:"address"`
	Type          string `json:"type"`
	InstanceCount int    `json:"instance_count"`
}

// ChangedEntry represents a resource present in both versions with differing attributes.
type ChangedEntry struct {
	Address string         `json:"address"`
	Type    string         `json:"type"`
	Before  map[string]any `json:"before"`
	After   map[string]any `json:"after"`
}

// ListVersions returns state version history for a stack, newest first.
// GET /api/v1/stacks/:id/state/versions
func (h *Handler) ListVersions(c echo.Context) error {
	stackID := c.Param("id")
	orgID := c.Get("orgID").(string)
	ctx := c.Request().Context()

	var exists bool
	if err := h.pool.QueryRow(ctx, `
		SELECT EXISTS(SELECT 1 FROM stacks WHERE id = $1 AND org_id = $2)
	`, stackID, orgID).Scan(&exists); err != nil || !exists {
		return echo.NewHTTPError(http.StatusNotFound, "stack not found")
	}

	if err := requireStackRead(c, h.pool, stackID, orgID); err != nil {
		return err
	}

	rows, err := h.pool.Query(ctx, `
		SELECT id, run_id, serial, resource_count, created_at
		FROM state_versions
		WHERE stack_id = $1
		ORDER BY created_at DESC
		LIMIT 50
	`, stackID)
	if err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, err.Error())
	}
	defer rows.Close()

	versions := []StateVersion{}
	for rows.Next() {
		var v StateVersion
		if err := rows.Scan(&v.ID, &v.RunID, &v.Serial, &v.ResourceCount, &v.CreatedAt); err != nil {
			continue
		}
		versions = append(versions, v)
	}
	return c.JSON(http.StatusOK, versions)
}

// GetVersionDiff computes the diff between a state version and its predecessor.
// GET /api/v1/stacks/:id/state/versions/:versionID/diff
func (h *Handler) GetVersionDiff(c echo.Context) error {
	stackID := c.Param("id")
	versionID := c.Param("versionID")
	orgID := c.Get("orgID").(string)
	ctx := c.Request().Context()

	var exists bool
	if err := h.pool.QueryRow(ctx, `
		SELECT EXISTS(SELECT 1 FROM stacks WHERE id = $1 AND org_id = $2)
	`, stackID, orgID).Scan(&exists); err != nil || !exists {
		return echo.NewHTTPError(http.StatusNotFound, "stack not found")
	}

	if err := requireStackRead(c, h.pool, stackID, orgID); err != nil {
		return err
	}

	// Load the target version.
	var targetSerial int64
	var targetKey string
	if err := h.pool.QueryRow(ctx, `
		SELECT serial, storage_key FROM state_versions WHERE id = $1 AND stack_id = $2
	`, versionID, stackID).Scan(&targetSerial, &targetKey); err != nil {
		return echo.NewHTTPError(http.StatusNotFound, "state version not found")
	}

	// Load the predecessor (next-lower serial for this stack).
	var prevID *string
	var prevKey *string
	var pid, pkey string
	if err := h.pool.QueryRow(ctx, `
		SELECT id, storage_key FROM state_versions
		WHERE stack_id = $1 AND serial < $2
		ORDER BY serial DESC LIMIT 1
	`, stackID, targetSerial).Scan(&pid, &pkey); err == nil {
		prevID = &pid
		prevKey = &pkey
	}

	toData, err := h.storage.GetStateVersion(ctx, stackID, versionID)
	if err != nil || toData == nil {
		return echo.NewHTTPError(http.StatusNotFound, "state snapshot not available")
	}

	diff := StateDiff{
		FromVersionID: prevID,
		ToVersionID:   versionID,
		Added:         []DiffEntry{},
		Removed:       []DiffEntry{},
		Changed:       []ChangedEntry{},
	}

	if prevKey == nil {
		// First version — everything is "added".
		newRes := parseStateResources(toData)
		for addr, r := range newRes {
			diff.Added = append(diff.Added, DiffEntry{Address: addr, Type: r.rtype, InstanceCount: r.count})
		}
		return c.JSON(http.StatusOK, diff)
	}

	// Extract versionID from storage key: "{stackID}/versions/{versionID}.json"
	prevVersionID := extractVersionID(*prevKey)
	fromData, err := h.storage.GetStateVersion(ctx, stackID, prevVersionID)
	if err != nil || fromData == nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "previous state snapshot not available")
	}

	oldRes := parseStateResources(fromData)
	newRes := parseStateResources(toData)
	diff.Added, diff.Removed, diff.Changed = buildDiff(oldRes, newRes)
	return c.JSON(http.StatusOK, diff)
}

// ── State diff helpers ────────────────────────────────────────────────────────

func buildDiff(old, new map[string]parsedResource) (added []DiffEntry, removed []DiffEntry, changed []ChangedEntry) {
	added, removed, changed = []DiffEntry{}, []DiffEntry{}, []ChangedEntry{}
	for addr, r := range new {
		if _, ok := old[addr]; !ok {
			added = append(added, DiffEntry{Address: addr, Type: r.rtype, InstanceCount: r.count})
		}
	}
	for addr, r := range old {
		if _, ok := new[addr]; !ok {
			removed = append(removed, DiffEntry{Address: addr, Type: r.rtype, InstanceCount: r.count})
		}
	}
	for addr, nr := range new {
		or, ok := old[addr]
		if !ok {
			continue
		}
		before, after, chg := diffAttrs(or.attrs, nr.attrs)
		if chg {
			changed = append(changed, ChangedEntry{Address: addr, Type: nr.rtype, Before: before, After: after})
		}
	}
	return
}

type parsedResource struct {
	rtype string
	count int
	attrs map[string]any // merged attributes of all instances
}

func parseStateResources(data []byte) map[string]parsedResource {
	var raw struct {
		Resources []struct {
			Module    string `json:"module"`
			Mode      string `json:"mode"`
			Type      string `json:"type"`
			Name      string `json:"name"`
			Instances []struct {
				Attributes map[string]any `json:"attributes"`
			} `json:"instances"`
		} `json:"resources"`
	}
	if err := json.Unmarshal(data, &raw); err != nil {
		return nil
	}
	out := make(map[string]parsedResource, len(raw.Resources))
	for _, r := range raw.Resources {
		if r.Mode != "managed" {
			continue
		}
		addr := r.Type + "." + r.Name
		if r.Module != "" {
			addr = r.Module + "." + addr
		}
		merged := map[string]any{}
		for _, inst := range r.Instances {
			for k, v := range inst.Attributes {
				merged[k] = v
			}
		}
		out[addr] = parsedResource{rtype: r.Type, count: len(r.Instances), attrs: merged}
	}
	return out
}

// diffAttrs returns only the attribute keys that changed between old and new,
// capping string values at 512 chars to keep diffs readable.
func diffAttrs(old, new map[string]any) (before, after map[string]any, changed bool) {
	before, after = map[string]any{}, map[string]any{}
	allKeys := map[string]struct{}{}
	for k := range old {
		allKeys[k] = struct{}{}
	}
	for k := range new {
		allKeys[k] = struct{}{}
	}
	for k := range allKeys {
		ov, inOld := old[k]
		nv, inNew := new[k]
		ov = truncate(ov)
		nv = truncate(nv)
		equal := fmt.Sprintf("%v", ov) == fmt.Sprintf("%v", nv)
		if equal && inOld == inNew {
			continue
		}
		changed = true
		if inOld {
			before[k] = ov
		}
		if inNew {
			after[k] = nv
		}
	}
	return before, after, changed
}

func truncate(v any) any {
	s, ok := v.(string)
	if ok && len(s) > 512 {
		return s[:512] + "…"
	}
	return v
}

func extractVersionID(storageKey string) string {
	// key format: "{stackID}/versions/{versionID}.json"
	parts := storageKey
	if idx := len(parts) - len(".json"); idx > 0 && parts[idx:] == ".json" {
		parts = parts[:idx]
	}
	for i := len(parts) - 1; i >= 0; i-- {
		if parts[i] == '/' {
			return parts[i+1:]
		}
	}
	return parts
}

func (h *Handler) assertLockHolder(ctx context.Context, stackID, lockID string) error {
	var storedLockID string
	err := h.pool.QueryRow(ctx, `SELECT lock_id FROM state_locks WHERE stack_id = $1`, stackID).Scan(&storedLockID)
	if err == pgx.ErrNoRows {
		return nil // not locked, allow
	}
	if err != nil {
		return err
	}
	if lockID != "" && storedLockID != lockID {
		return echo.NewHTTPError(http.StatusConflict, "lock ID mismatch")
	}
	return nil
}
