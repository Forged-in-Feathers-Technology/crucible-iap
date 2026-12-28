// SPDX-License-Identifier: AGPL-3.0-or-later
package storage

import (
	"strings"
	"testing"
)

func TestRegistryKeysArePerOrg(t *testing.T) {
	const orgA, orgB = "11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"
	moduleA, errA := ModuleKey(orgA, "acme", "vpc", "aws", "1.0.0")
	moduleB, errB := ModuleKey(orgB, "acme", "vpc", "aws", "1.0.0")
	providerA, errC := ProviderKey(orgA, "acme", "cloud", "1.0.0", "linux", "amd64")
	if errA != nil || errB != nil || errC != nil || moduleA == moduleB ||
		!strings.HasPrefix(moduleA, "org-registry/"+orgA+"/") || !strings.HasPrefix(providerA, "org-registry/"+orgA+"/") {
		t.Fatalf("keys: %q %q %q (%v %v %v)", moduleA, moduleB, providerA, errA, errB, errC)
	}
	for _, bad := range []string{"..", ".", "", "a/b", "../x"} {
		if _, err := ModuleKey(orgA, bad, "vpc", "aws", "1.0.0"); err == nil {
			t.Errorf("namespace %q accepted", bad)
		}
	}
	if _, err := ModuleKey("..", "acme", "vpc", "aws", "1.0.0"); err == nil {
		t.Error("non-UUID org accepted")
	}
}
