// SPDX-License-Identifier: AGPL-3.0-or-later
package main

import "testing"

func TestLoadRunnerConfig_DefaultImage(t *testing.T) {
	t.Setenv("RUNNER_DEFAULT_IMAGE", "")
	if got := loadRunnerConfig().RunnerDefaultImage; got != defaultRunnerImage {
		t.Fatalf("RunnerDefaultImage = %q, want %q", got, defaultRunnerImage)
	}
}

func TestLoadRunnerConfig_ImageOverride(t *testing.T) {
	t.Setenv("RUNNER_DEFAULT_IMAGE", "registry.example/runner:1")
	if got := loadRunnerConfig().RunnerDefaultImage; got != "registry.example/runner:1" {
		t.Fatalf("RunnerDefaultImage = %q, want the override", got)
	}
}

func TestRunnerAPIURL(t *testing.T) {
	t.Setenv("RUNNER_API_URL", "")
	if got := runnerAPIURL("https://crucible.example"); got != "https://crucible.example" {
		t.Fatalf("unset: got %q, want the agent URL", got)
	}
	t.Setenv("RUNNER_API_URL", "http://crucible-api:8080")
	if got := runnerAPIURL("https://crucible.example"); got != "http://crucible-api:8080" {
		t.Fatalf("set: got %q, want the override", got)
	}
}
