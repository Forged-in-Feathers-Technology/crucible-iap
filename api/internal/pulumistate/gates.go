// SPDX-License-Identifier: AGPL-3.0-or-later

package pulumistate

import "net/http"

type gateError struct {
	code int
	msg  string
}

func (e *gateError) Error() string { return e.msg }

var (
	errPreviewMutation = &gateError{http.StatusForbidden, "preview runs cannot change state"}
	errPendingOps      = &gateError{http.StatusConflict, "an earlier run left pending operations; review and acknowledge them on the stack's State tab"}
	errStalePreview    = &gateError{http.StatusConflict, "state changed since the preview; start a new run"}
	errWriterActive    = &gateError{http.StatusConflict, "another run is changing this stack's state"}
	errInactiveRun     = &gateError{http.StatusConflict, "this run is no longer in the active execution phase; start a new run"}
	errPreviewWrite    = &gateError{http.StatusConflict, "a preview cannot write state"}
	errStaleLease      = &gateError{http.StatusConflict, "this run no longer holds the stack's state lease; start a new run"}
)

type mutationInput struct {
	phase           string
	dryRun          bool
	pendingOps      int
	previewRevision *int64
	revision        int64
	liveLease       bool
}

func checkMutation(in mutationInput) *gateError {
	switch {
	case in.dryRun:
		return nil
	case in.phase != "apply":
		return errPreviewMutation
	case in.pendingOps > 0:
		return errPendingOps
	case in.previewRevision == nil || *in.previewRevision != in.revision:
		return errStalePreview
	case in.liveLease:
		return errWriterActive
	default:
		return nil
	}
}

// Use the signed phase to decide which operation a job may perform. The
// status check limits that grant to its active execution window.
func activePhase(phase, status string) bool {
	if status == "preparing" {
		return true
	}
	if phase == "apply" {
		return status == "applying"
	}
	return status == "planning"
}
