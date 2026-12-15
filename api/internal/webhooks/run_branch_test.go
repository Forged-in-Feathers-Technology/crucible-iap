// SPDX-License-Identifier: AGPL-3.0-or-later
package webhooks

import "testing"

func TestRunBranch(t *testing.T) {
	cases := []struct {
		name  string
		event webhookEvent
		want  string
	}{
		{"proposed run clones the PR head branch", webhookEvent{runType: "proposed", branch: "feature/x"}, "feature/x"},
		{"tracked run keeps the stack branch", webhookEvent{runType: "tracked", branch: "master"}, "master"},
		{"proposed run without a branch keeps the stack branch", webhookEvent{runType: "proposed"}, "master"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := runBranch(&tc.event, "master"); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}
