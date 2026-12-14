// SPDX-License-Identifier: AGPL-3.0-or-later

package pulumistate

import "testing"

func TestCheckMutation(t *testing.T) {
	rev := int64(12)
	stale := int64(11)
	for _, tc := range []struct {
		name string
		in   mutationInput
		want *gateError
	}{
		{"dry run", mutationInput{phase: "preview", dryRun: true, pendingOps: 1, liveLease: true}, nil},
		{"preview cannot mutate", mutationInput{phase: "preview", pendingOps: 1}, errPreviewMutation},
		{"pending operations win over stale preview", mutationInput{phase: "apply", pendingOps: 1}, errPendingOps},
		{"missing preview", mutationInput{phase: "apply", revision: rev}, errStalePreview},
		{"outdated preview", mutationInput{phase: "apply", previewRevision: &stale, revision: rev}, errStalePreview},
		{"matching preview with live writer", mutationInput{phase: "apply", previewRevision: &rev, revision: rev, liveLease: true}, errWriterActive},
		{"matching preview", mutationInput{phase: "apply", previewRevision: &rev, revision: rev}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := checkMutation(tc.in); err != tc.want {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
}
