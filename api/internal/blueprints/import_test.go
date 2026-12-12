// SPDX-License-Identifier: AGPL-3.0-or-later
package blueprints

import (
	"errors"
	"testing"

	"github.com/ponack/crucible-iap/internal/toolversion"
)

func TestApplyImportDefaults_Defaults(t *testing.T) {
	req := BlueprintExport{Name: "x"}
	if err := applyImportDefaults(&req); err != nil {
		t.Fatal(err)
	}
	if req.Tool != "opentofu" || req.RepoBranch != "main" || req.ProjectRoot != "." || req.VCSProvider != "github" {
		t.Fatalf("defaults not applied: %+v", req)
	}
}

func TestApplyImportDefaults_KeepsValues(t *testing.T) {
	req := BlueprintExport{Name: "x", Tool: "terraform", RepoBranch: "dev", ProjectRoot: "infra", VCSProvider: "gitlab", ToolVersion: "1.10.5"}
	if err := applyImportDefaults(&req); err != nil {
		t.Fatal(err)
	}
	if req.Tool != "terraform" || req.RepoBranch != "dev" || req.ProjectRoot != "infra" || req.VCSProvider != "gitlab" || req.ToolVersion != "1.10.5" {
		t.Fatalf("values changed: %+v", req)
	}
}

func TestApplyImportDefaults_InvalidVersion(t *testing.T) {
	req := BlueprintExport{Name: "x", ToolVersion: "latest"}
	if err := applyImportDefaults(&req); !errors.Is(err, toolversion.ErrInvalid) {
		t.Fatalf("want ErrInvalid, got %v", err)
	}
}
