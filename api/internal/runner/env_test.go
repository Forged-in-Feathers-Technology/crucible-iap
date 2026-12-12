// SPDX-License-Identifier: AGPL-3.0-or-later
package runner

import (
	"strings"
	"testing"
)

func fullSpec(tool string) JobSpec {
	return JobSpec{
		RunID: "0b1c2d3e-aaaa-bbbb-cccc-000000000001", StackID: "0b1c2d3e-aaaa-bbbb-cccc-000000000002", Tool: tool, ToolVersion: "1.2.3",
		RunnerImage: "img", JobToken: "tok", APIURL: "http://api", RepoURL: "https://example.invalid/r.git",
		RepoBranch: "main", ProjectRoot: ".", RunType: "tracked", VCSToken: "vcs",
		ExtraEnv:     []string{"STACK_VAR=1"},
		OIDCToken:    "jwt",
		OIDCProvider: "aws", AWSOIDCRoleARN: "arn:aws:iam::000000000000:role/x",
	}
}

func TestRunEnv_NoObjectStoreCredentials(t *testing.T) {
	for _, tool := range []string{"opentofu", "terraform", "terragrunt", "ansible", "pulumi"} {
		t.Run(tool, func(t *testing.T) {
			env := runEnv(fullSpec(tool))
			for _, e := range env {
				name, _, _ := strings.Cut(e, "=")
				if strings.Contains(strings.ToUpper(name), "MINIO") {
					t.Errorf("%s: env carries object-store entry %q", tool, name)
				}
				if strings.HasPrefix(e, "AWS_ACCESS_KEY_ID=") || strings.HasPrefix(e, "AWS_SECRET_ACCESS_KEY=") {
					t.Errorf("%s: env carries AWS key entry %q", tool, name)
				}
			}
		})
	}
}

func TestRunEnv_ExtraEnvLast(t *testing.T) {
	spec := fullSpec("opentofu")
	spec.OIDCToken, spec.OIDCProvider = "", ""
	env := runEnv(spec)
	lastCrucible, firstExtra := -1, -1
	for i, e := range env {
		switch {
		case e == "STACK_VAR=1":
			firstExtra = i
		case strings.HasPrefix(e, "CRUCIBLE_"):
			lastCrucible = i
		}
	}
	if firstExtra < 0 || lastCrucible < 0 || firstExtra < lastCrucible {
		t.Fatalf("ExtraEnv must follow every CRUCIBLE_* entry: extra=%d lastCrucible=%d", firstExtra, lastCrucible)
	}
}
