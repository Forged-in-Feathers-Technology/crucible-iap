// SPDX-License-Identifier: AGPL-3.0-or-later

package runner

import "testing"

func TestJobPhase(t *testing.T) {
	for _, runType := range []string{"apply", "apply-destroy"} {
		if got := JobPhase(runType); got != "apply" {
			t.Errorf("JobPhase(%q) = %q, want apply", runType, got)
		}
	}
	for _, runType := range []string{"tracked", "proposed", "destroy", "plan", "drift", ""} {
		if got := JobPhase(runType); got != "preview" {
			t.Errorf("JobPhase(%q) = %q, want preview", runType, got)
		}
	}
}
