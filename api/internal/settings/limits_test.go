// SPDX-License-Identifier: AGPL-3.0-or-later
package settings

import "testing"

func TestValidateRunnerFields_TimeoutBounds(t *testing.T) {
	for _, tc := range []struct {
		minutes int
		valid   bool
	}{{480, true}, {481, false}} {
		err := validateRunnerFields(nil, &tc.minutes, nil, nil, nil)
		if (err == nil) != tc.valid {
			t.Errorf("minutes=%d err=%v", tc.minutes, err)
		}
		if err != nil && err.Error() != "runner_job_timeout_mins must be between 1 and 480" {
			t.Errorf("validation message changed: %v", err)
		}
	}
}
