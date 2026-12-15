// SPDX-License-Identifier: AGPL-3.0-or-later
package stacks

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/ponack/crucible-iap/internal/toolversion"
)

// PulumiBackendDocURL points at the operator-guide section on Pulumi state.
// Keep in sync with PULUMI_BACKEND_DOC_URL in ui/src/lib/api/stacks.ts.
const PulumiBackendDocURL = "https://github.com/Forged-in-Feathers-Technology/crucible-iap/blob/main/docs/operator-guide.md#pulumi-state"

// backendHistory is what is known about where a stack's Pulumi state lives.
type backendHistory struct {
	mode         string // "managed", "external" or "" before the first run
	managedState bool   // Crucible holds resources or pending operations
}

// pulumiBackendWarning says when saved variables would move a stack to another
// state backend. It is advice only: dispatch decides on the final environment.
func pulumiBackendWarning(tool string, external bool, history backendHistory, lookupErr error) string {
	if tool != "pulumi" {
		return ""
	}
	if lookupErr != nil {
		slog.Warn("stacks: Pulumi backend lookup failed", "err", lookupErr)
		return "Crucible could not check which Pulumi state backend this stack selects. " +
			"Each run checks its final environment before it starts. See " + PulumiBackendDocURL
	}
	switch {
	case external && (history.mode == "managed" || history.mode == "" && history.managedState):
		return "PULUMI_BACKEND_URL now points away from the state Crucible holds for this stack. " +
			"The next run stops until an administrator approves the change on the State tab. " +
			"State is not copied, so move it first. See " + PulumiBackendDocURL
	case !external && history.mode == "external":
		return "This stack last used an external Pulumi backend and no PULUMI_BACKEND_URL is saved now. " +
			"The next run stops until the move to Crucible-held state is approved or its state is uploaded. " +
			"If an external secret store provides the URL, you can ignore this notice. See " + PulumiBackendDocURL
	}
	return ""
}

// toolVersionError builds the advisory for a stored tool_version that fails
// validation (a legacy value saved before create/PATCH checked it). The value is
// Go-quoted so control characters never reach the page raw. Empty when the
// value is valid or unset. Nothing here rewrites the stored value (D-11).
func toolVersionError(v string) string {
	err := toolversion.Validate(v)
	if err == nil {
		return ""
	}
	return fmt.Sprintf("Saved tool_version %q is invalid: %v. Runs of this stack fail before any download until you fix or clear it under Edit, Runtime.", v, err)
}

// annotateStack sets the advisory fields on s: ToolVersionError for any tool,
// Warning for Pulumi stacks. Both are computed per request and never stored.
// The Pulumi query reads names only (never value_enc) and matches the name
// exactly and case-sensitively, like the run environment.
func (h *Handler) annotateStack(ctx context.Context, s *Stack) {
	s.ToolVersionError = toolVersionError(s.ToolVersion)
	if s.Tool != "pulumi" {
		return
	}
	external, history, err := h.pulumiSelection(ctx, s.ID, s.OrgID)
	s.Warning = pulumiBackendWarning(s.Tool, external, history, err)
}

// pulumiSelection reads the one variable that selects a backend, with the same
// precedence as a run: the stack's own value, else the last attached set's.
func (h *Handler) pulumiSelection(ctx context.Context, stackID, orgID string) (bool, backendHistory, error) {
	var history backendHistory
	if err := h.pool.QueryRow(ctx, `
		SELECT COALESCE(s.pulumi_backend_mode, ''),
		       COALESCE((SELECT resource_count > 0 OR pending_ops > 0 FROM pulumi_states WHERE stack_id = s.id), false)
		FROM stacks s WHERE s.id = $1 AND s.org_id = $2
	`, stackID, orgID).Scan(&history.mode, &history.managedState); err != nil {
		return false, history, err
	}
	var enc []byte
	var setID *string
	err := h.pool.QueryRow(ctx, `
		SELECT value_enc, set_id FROM (
			SELECT value_enc, NULL::text AS set_id, 1 AS rank, now() AS attached_at
			FROM stack_env_vars WHERE stack_id = $1 AND org_id = $2 AND name = 'PULUMI_BACKEND_URL'
			UNION ALL
			SELECT v.value_enc, v.variable_set_id::text, 0, svs.attached_at
			FROM stack_variable_sets svs JOIN variable_set_vars v ON v.variable_set_id = svs.variable_set_id
			WHERE svs.stack_id = $1 AND svs.org_id = $2 AND v.org_id = $2 AND v.name = 'PULUMI_BACKEND_URL'
		) candidates ORDER BY rank DESC, attached_at DESC LIMIT 1
	`, stackID, orgID).Scan(&enc, &setID)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, history, nil
	}
	if err != nil {
		return false, history, err
	}
	var value []byte
	if setID == nil {
		value, err = h.vault.Decrypt(stackID, enc)
	} else {
		value, err = h.vault.DecryptFor("crucible-varset:"+*setID, enc)
	}
	return strings.TrimSpace(string(value)) != "", history, err
}
