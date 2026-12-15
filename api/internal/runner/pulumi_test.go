// SPDX-License-Identifier: AGPL-3.0-or-later

package runner

import (
	"slices"
	"testing"

	"github.com/docker/docker/api/types/image"
	dockerspec "github.com/moby/docker-image-spec/specs-go/v1"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
)

func TestRunEnv_ManagedPulumiOwnsBackendAndIdentity(t *testing.T) {
	env := runEnv(JobSpec{
		RunID: "run", JobToken: "token", APIURL: "http://api", Tool: "pulumi", ManagedPulumi: true,
		ExtraEnv: []string{
			"PULUMI_BACKEND_URL=  ", "CRUCIBLE_API_URL=http://elsewhere", "CRUCIBLE_JOB_TOKEN=forged",
			"CRUCIBLE_RUN_ID=other", "PULUMI_CONFIG_PASSPHRASE=keep",
		},
	})
	for _, want := range []string{"CRUCIBLE_API_URL=http://api", "CRUCIBLE_JOB_TOKEN=token", "PULUMI_CONFIG_PASSPHRASE=keep"} {
		if !slices.Contains(env, want) {
			t.Errorf("missing %s", want)
		}
	}
	for _, not := range []string{"PULUMI_BACKEND_URL=  ", "CRUCIBLE_API_URL=http://elsewhere", "CRUCIBLE_JOB_TOKEN=forged", "CRUCIBLE_RUN_ID=other"} {
		if slices.Contains(env, not) {
			t.Errorf("kept %s", not)
		}
	}
}

func TestRunEnv_ExternalPulumiPassesOnlyTheEffectiveURL(t *testing.T) {
	env := runEnv(JobSpec{
		Tool:     "pulumi",
		ExtraEnv: []string{"PULUMI_BACKEND_URL=s3://old", "OTHER=1", "OTHER=2", "PULUMI_BACKEND_URL=s3://new"},
	})
	if slices.Contains(env, "PULUMI_BACKEND_URL=s3://old") || !slices.Contains(env, "PULUMI_BACKEND_URL=s3://new") ||
		!slices.Contains(env, "OTHER=1") {
		t.Fatalf("env = %q", env)
	}
}

func TestContractTooOld_ManagedPulumiNeedsContract3(t *testing.T) {
	info := image.InspectResponse{Config: &dockerspec.DockerOCIImageConfig{
		ImageConfig: ocispec.ImageConfig{Labels: map[string]string{RunnerContractLabel: "2"}},
	}}
	if _, old := contractTooOld("img", info, MinRunnerContract); old {
		t.Error("contract 2 must still run other jobs")
	}
	if _, old := contractTooOld("img", info, ManagedPulumiContract); !old {
		t.Error("contract 2 must not run managed Pulumi jobs")
	}
}
