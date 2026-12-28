// SPDX-License-Identifier: AGPL-3.0-or-later
package registry

import "testing"

// Coordinates become object key segments, so none may contain a separator.
func TestValidateModuleVersion(t *testing.T) {
	for version, ok := range map[string]bool{
		"1.2.3": true, "1.2.3-rc.1": true, "1.2.3+build.5": true,
		"1.2.3/../x": false, "1.2.3/x": false, "1.2.3 x": false, "1.2": false,
	} {
		if err := validateModuleFields("acme", "vpc", "aws", version); (err == nil) != ok {
			t.Errorf("%q: err=%v, want accepted=%v", version, err, ok)
		}
	}
}
