// SPDX-License-Identifier: AGPL-3.0-or-later
package stacks

import (
	"context"
	"log/slog"
)

// PulumiBackendDocURL points at the operator-guide section that explains how
// to give a Pulumi stack its own state backend. Keep in sync with
// PULUMI_BACKEND_DOC_URL in ui/src/lib/api/stacks.ts.
const PulumiBackendDocURL = "https://github.com/Forged-in-Feathers-Technology/crucible-iap/blob/main/docs/operator-guide.md#move-pulumi-state-out-of-minio"

// pulumiBackendWarning builds the advisory shown on a Pulumi stack that has no
// PULUMI_BACKEND_URL env var. It is empty for every other tool, and when the
// variable is present. A failed lookup degrades to a "could not check" text
// instead of failing the request (D-02: warn, never reject).
func pulumiBackendWarning(tool string, hasBackend bool, lookupErr error) string {
	if tool != "pulumi" {
		return ""
	}
	if lookupErr != nil {
		slog.Warn("stacks: PULUMI_BACKEND_URL lookup failed", "err", lookupErr)
		return "Crucible could not check whether this Pulumi stack has PULUMI_BACKEND_URL. " +
			"Runs will fail without it, because Crucible no longer stores Pulumi state. See " + PulumiBackendDocURL
	}
	if hasBackend {
		return ""
	}
	return "This Pulumi stack has no PULUMI_BACKEND_URL env var on the stack or an attached variable set. " +
		"Runs will fail until you set it, because Crucible no longer stores Pulumi state. " +
		"If an external secret store provides it, you can ignore this notice. See " + PulumiBackendDocURL
}

// annotateStack sets s.Warning for Pulumi stacks. It is advisory, computed per
// request and never stored. The query reads names only (never value_enc) and
// matches the name exactly and case-sensitively, like the run environment.
func (h *Handler) annotateStack(ctx context.Context, s *Stack) {
	if s.Tool != "pulumi" {
		return
	}
	var has bool
	err := h.pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM stack_env_vars
			WHERE stack_id = $1 AND org_id = $2 AND name = 'PULUMI_BACKEND_URL'
		) OR EXISTS (
			SELECT 1 FROM stack_variable_sets svs
			JOIN variable_set_vars v ON v.variable_set_id = svs.variable_set_id
			WHERE svs.stack_id = $1 AND svs.org_id = $2 AND v.org_id = $2
			  AND v.name = 'PULUMI_BACKEND_URL'
		)
	`, s.ID, s.OrgID).Scan(&has)
	s.Warning = pulumiBackendWarning(s.Tool, has, err)
}
