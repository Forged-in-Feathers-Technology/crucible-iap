// SPDX-License-Identifier: AGPL-3.0-or-later
// Runner spawns ephemeral Docker containers for each infrastructure run.
// Security model: read-only rootfs, no-new-privileges, tmpfs workspace, scoped JWT auth.
package runner

import (
	"context"
	"encoding/json"
	"fmt"
	cerrdefs "github.com/containerd/errdefs"
	"io"
	"log/slog"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/network"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/ponack/crucible-iap/internal/config"
	"github.com/ponack/crucible-iap/internal/toolversion"
)

// JobSpec defines what the runner needs to execute.
type JobSpec struct {
	RunStatus      func(context.Context) (string, error) // nil disables operator cancellation
	RunID          string
	StackID        string
	Tool           string // opentofu | terraform | ansible | pulumi
	ToolVersion    string // empty = use version baked into runner image
	RunnerImage    string
	JobToken       string // short-lived JWT scoped to this run
	APIURL         string // Crucible API base URL for callbacks
	RepoURL        string
	RepoBranch     string
	ProjectRoot    string
	RunType        string   // tracked | proposed | destroy | apply | apply-destroy
	VCSToken       string   // plaintext token for authenticated git clone; empty = public repo
	ExtraEnv       []string // decrypted stack env vars as KEY=VALUE strings
	MemoryLimit    string   // Docker memory limit, e.g. "2g" — overrides config default if non-empty
	CPULimit       string   // Docker CPU limit, e.g. "1.0" — overrides config default if non-empty
	TimeoutMinutes int      // Job timeout — overrides config default if > 0

	// OIDC workload identity federation — if set, an OIDC JWT is injected into
	// /tmp inside the container and cloud-specific env vars are added.
	OIDCToken    string // signed JWT issued by oidcprovider
	OIDCProvider string // "aws" | "gcp" | "azure" | "vault" | "authentik" | "generic"
	// AWS
	AWSOIDCRoleARN string
	// GCP
	GCPOIDCAudience            string
	GCPOIDCServiceAccountEmail string
	// Azure
	AzureOIDCTenantID       string
	AzureOIDCClientID       string
	AzureOIDCSubscriptionID string
	// Vault JWT auth
	VaultAddr  string
	VaultRole  string
	VaultMount string
	// Authentik
	AuthentikURL      string
	AuthentikClientID string
	// Generic OIDC (Keycloak, Zitadel, Dex, …)
	GenericTokenURL string
	GenericClientID string
	GenericScope    string
	// ManagedPulumi means the server authorized Crucible-held Pulumi state.
	ManagedPulumi bool
}

type Runner struct {
	docker DockerAPI
	cfg    *config.Config

	// Image refresh state (image.go). The maps are created lazily under imgMu.
	images       imageAPI
	now          func() time.Time
	imgMu        sync.Mutex
	imgLocks     map[string]*sync.Mutex
	pulledAt     map[string]time.Time
	pullFailedAt map[string]time.Time
}

func New(cfg *config.Config) (*Runner, error) {
	docker, err := client.NewClientWithOpts(client.FromEnv, client.WithAPIVersionNegotiation())
	if err != nil {
		return nil, fmt.Errorf("connect to docker: %w", err)
	}
	r := NewWithDocker(docker, cfg)
	r.validateNetwork(context.Background())
	// Refresh the default runner image in the background so an upgrade
	// (docker compose pull && up -d restarts this process) picks up the new
	// image without the registry being a start-up dependency.
	go r.startupRefresh(context.Background(), cfg.RunnerDefaultImage)
	return r, nil
}

// Ping checks that the Docker daemon answers on the configured socket. The
// client connects lazily, so New succeeds even when the socket is unreachable.
func (r *Runner) Ping(ctx context.Context) error {
	if _, err := r.docker.Ping(ctx); err != nil {
		return fmt.Errorf("ping docker: %w", err)
	}
	return nil
}

// validateNetwork checks the configured runner network exists and logs an
// actionable warning if not. Runs once at startup so operators learn about
// misconfiguration before the first job is queued, not mid-run. It returns the
// matched network, or nil when the lookup failed or the network is missing.
func (r *Runner) validateNetwork(ctx context.Context) *network.Summary {
	networks, err := r.docker.NetworkList(ctx, network.ListOptions{
		Filters: filters.NewArgs(filters.Arg("name", r.cfg.RunnerNetwork)),
	})
	if err != nil {
		slog.Warn("could not verify runner network — Docker API error", "network", r.cfg.RunnerNetwork, "err", err)
		return nil
	}
	for i := range networks {
		if networks[i].Name == r.cfg.RunnerNetwork {
			return &networks[i]
		}
	}
	slog.Warn("runner network does not exist — containers will fail to start",
		"network", r.cfg.RunnerNetwork,
		"hint", fmt.Sprintf("docker network create %s", r.cfg.RunnerNetwork),
	)
	return nil
}

// networkRanges extracts the masked subnets and the gateway addresses from a
// Docker IPAM config. A subnet with no usable Gateway gets Docker's default,
// the first address after the network address. Unparsable subnets are skipped.
func networkRanges(ipam network.IPAM) (cidrs, gateways []string) {
	for _, c := range ipam.Config {
		prefix, err := netip.ParsePrefix(c.Subnet)
		if err != nil {
			continue
		}
		prefix = prefix.Masked()
		cidrs = append(cidrs, prefix.String())
		if gw, err := netip.ParseAddr(c.Gateway); err == nil {
			gateways = append(gateways, gw.Unmap().String())
		} else {
			gateways = append(gateways, prefix.Addr().Next().String())
		}
	}
	return cidrs, gateways
}

// RecordNetworkRanges stores the runner network's subnets and gateways in
// runner_networks so the API can tell run containers apart from proxies when it
// decides whose forwarding headers to trust. A Docker error or a missing
// network is only logged (runs cannot start without the network anyway); a
// database error is returned.
func (r *Runner) RecordNetworkRanges(ctx context.Context, pool *pgxpool.Pool) error {
	n := r.validateNetwork(ctx)
	if n == nil {
		return nil
	}
	cidrs, gateways := networkRanges(n.IPAM)
	if err := recordNetworkRanges(ctx, pool, n.Name, cidrs, gateways); err != nil {
		return err
	}
	slog.Info("runner: recorded network ranges", "network", n.Name, "cidrs", cidrs, "gateways", gateways)
	return nil
}

// recordNetworkRanges upserts one row per network name.
func recordNetworkRanges(ctx context.Context, pool *pgxpool.Pool, name string, cidrs, gateways []string) error {
	if cidrs == nil {
		cidrs = []string{}
	}
	if gateways == nil {
		gateways = []string{}
	}
	_, err := pool.Exec(ctx, `
		INSERT INTO runner_networks (name, cidrs, gateways, recorded_at)
		VALUES ($1, $2, $3, now())
		ON CONFLICT (name) DO UPDATE
		SET cidrs = EXCLUDED.cidrs, gateways = EXCLUDED.gateways, recorded_at = now()
	`, name, cidrs, gateways)
	if err != nil {
		return fmt.Errorf("record runner network ranges: %w", err)
	}
	return nil
}

// logline writes a prefixed informational line directly to logWriter so it
// appears in the run log regardless of container output.
func logline(w io.Writer, format string, args ...any) {
	fmt.Fprintf(w, "[crucible] "+format+"\n", args...)
}

// ExecutionRunType distinguishes confirmed destroys from updates for the tools
// that do not apply a saved plan.
func ExecutionRunType(tool, phase, originalType string) string {
	replans := tool == "pulumi" || tool == "terragrunt" || tool == "ansible"
	if replans && phase == "apply" && originalType == "destroy" {
		return "apply-destroy"
	}
	return phase
}

// JobPhase is the phase the managed Pulumi API trusts in runner job tokens.
func JobPhase(execRunType string) string {
	if execRunType == "apply" || execRunType == "apply-destroy" {
		return "apply"
	}
	return "preview"
}

// runEnv builds the container environment for one run. ExtraEnv (decrypted
// stack env vars) comes after Crucible's own CRUCIBLE_* entries so operators can
// override tool behaviour without touching the image; OIDC entries come last.
// It must never carry an object-store credential for any tool (SEC-03).
func runEnv(spec JobSpec) []string {
	env := []string{
		"CRUCIBLE_RUN_ID=" + spec.RunID,
		"CRUCIBLE_STACK_ID=" + spec.StackID,
		"CRUCIBLE_API_URL=" + spec.APIURL,
		"CRUCIBLE_JOB_TOKEN=" + spec.JobToken,
		"CRUCIBLE_TOOL=" + spec.Tool,
		"CRUCIBLE_REPO_URL=" + spec.RepoURL,
		"CRUCIBLE_REPO_BRANCH=" + spec.RepoBranch,
		"CRUCIBLE_PROJECT_ROOT=" + spec.ProjectRoot,
		"CRUCIBLE_RUN_TYPE=" + spec.RunType,
		"CRUCIBLE_VCS_TOKEN=" + spec.VCSToken, // empty string if no integration set
	}
	if spec.ToolVersion != "" {
		env = append(env, "CRUCIBLE_TOOL_VERSION="+spec.ToolVersion)
	}
	extra := spec.ExtraEnv
	switch {
	case spec.ManagedPulumi:
		extra = ManagedPulumiEnv(extra)
	case spec.Tool == "pulumi":
		extra = lastValueWins(extra, "PULUMI_BACKEND_URL", "CRUCIBLE_PULUMI_STACK")
	}
	for _, entry := range extra {
		if spec.RunType == "apply-destroy" && strings.HasPrefix(entry, "CRUCIBLE_RUN_TYPE=") {
			continue
		}
		env = append(env, entry)
	}
	env = append(env, oidcEnv(spec)...)
	return env
}

// ManagedPulumiEnv drops the variables a stack must not set when Crucible holds
// its state: a backend URL, and anything naming the API, the job or its token.
func ManagedPulumiEnv(env []string) []string {
	out := make([]string, 0, len(env))
	for _, entry := range env {
		switch key, _, _ := strings.Cut(entry, "="); key {
		case "PULUMI_BACKEND_URL", "CRUCIBLE_API_URL", "CRUCIBLE_JOB_TOKEN", "CRUCIBLE_RUN_ID",
			"CRUCIBLE_STACK_ID", "CRUCIBLE_TOOL", "CRUCIBLE_RUN_TYPE":
		default:
			out = append(out, entry)
		}
	}
	return out
}

// lastValueWins keeps only the final entry of each named variable, so the
// container sees the same value the server authorized.
func lastValueWins(env []string, keys ...string) []string {
	out := slices.Clone(env)
	for _, key := range keys {
		last := -1
		for i, entry := range out {
			if strings.HasPrefix(entry, key+"=") {
				last = i
			}
		}
		kept := out[:0]
		for i, entry := range out {
			if i == last || !strings.HasPrefix(entry, key+"=") {
				kept = append(kept, entry)
			}
		}
		out = kept
	}
	return out
}

// Execute spawns an ephemeral container for the given job and streams logs to w.
// The container is automatically removed on exit (--rm equivalent).
func (r *Runner) Execute(ctx context.Context, spec JobSpec, logWriter io.Writer) error {
	_, err := r.ExecuteConfirmed(ctx, spec, logWriter)
	return err
}

// ExecuteConfirmed is Execute that also reports whether the job container is
// known not to be running. false means Docker could not confirm it.
func (r *Runner) ExecuteConfirmed(ctx context.Context, spec JobSpec, logWriter io.Writer) (stopped bool, err error) {
	stopped = true // until a container has been asked to start
	if err := toolversion.Validate(spec.ToolVersion); err != nil {
		// %q keeps control characters out of the run log. The value is reported,
		// never fixed: legacy rows and agents are not rewritten (SEC-06).
		logline(logWriter, "ERROR: invalid tool_version %q: fix or clear tool_version on the stack", spec.ToolVersion)
		return true, fmt.Errorf("invalid tool_version %q: %w", spec.ToolVersion, err)
	}
	image := spec.RunnerImage
	if image == "" {
		image = r.cfg.RunnerDefaultImage
	}

	containerName := fmt.Sprintf("crucible-run-%s-%s", spec.RunID[:8], spec.RunType)

	// Write a preamble so the user can see exactly what the runner is launching.
	vcsAuth := "none (public repo)"
	if spec.VCSToken != "" {
		vcsAuth = "token (via org integration)"
	}
	logline(logWriter, "run_id=%s stack_id=%s", spec.RunID, spec.StackID)
	toolLabel := spec.Tool
	if spec.ToolVersion != "" {
		toolLabel += "@" + spec.ToolVersion
	}
	logline(logWriter, "image=%s tool=%s run_type=%s", image, toolLabel, spec.RunType)
	logline(logWriter, "repo=%s branch=%s project_root=%s", spec.RepoURL, spec.RepoBranch, spec.ProjectRoot)
	logline(logWriter, "vcs_auth=%s extra_env_vars=%d", vcsAuth, len(spec.ExtraEnv))
	logline(logWriter, "api_url=%s", spec.APIURL)
	logline(logWriter, "memory=%s cpu=%s timeout=%dm network=%s",
		coalesce(spec.MemoryLimit, r.cfg.RunnerMemoryLimit),
		coalesce(spec.CPULimit, r.cfg.RunnerCPULimit),
		func() int {
			if spec.TimeoutMinutes > 0 {
				return spec.TimeoutMinutes
			}
			return r.cfg.RunnerJobTimeoutMinutes
		}(),
		r.cfg.RunnerNetwork,
	)
	// Pull a missing or stale mutable image and enforce the runner contract.
	if err := r.prepareImage(ctx, image, spec.RunnerImage == "", requiredContract(spec), logWriter); err != nil {
		logline(logWriter, "ERROR: %v", err)
		return true, fmt.Errorf("prepare image: %w", err)
	}

	if status, _ := currentRunStatus(ctx, spec.RunStatus); status == "canceled" {
		return true, ErrRunCanceled
	}

	logline(logWriter, "--- spawning container %s ---", containerName)

	if err := r.prepareContainer(ctx, containerName, spec.RunID, logWriter); err != nil {
		return false, err
	}

	// Scoped environment: credentials injected as env vars, never in the image.
	// No object-store credential is ever part of it (SEC-03); see runEnv.
	env := runEnv(spec)

	containerID, err := r.createContainer(ctx, spec, image, containerName, env, logWriter)
	if err != nil {
		return true, err
	}
	exited := false
	defer func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), cleanupTimeout)
		defer cleanupCancel()
		removeErr := r.docker.ContainerRemove(cleanupCtx, containerID,
			container.RemoveOptions{Force: true})
		stopped = exited || removeErr == nil || cerrdefs.IsNotFound(removeErr)
	}()

	if err := r.docker.ContainerStart(ctx, containerID, container.StartOptions{}); err != nil {
		logline(logWriter, "ERROR: failed to start container: %v", err)
		return false, fmt.Errorf("start container: %w", err)
	}

	slog.Info("runner started", "container", containerName, "run_id", spec.RunID)

	timeoutMins := spec.TimeoutMinutes
	if timeoutMins <= 0 {
		timeoutMins = r.cfg.RunnerJobTimeoutMinutes
	}
	exited, err = r.streamAndWait(ctx, containerID, spec, timeoutMins, logWriter)
	return exited, err
}

// createContainer creates (but does not start) the ephemeral job container,
// logging actionable hints when common errors are detected.
func (r *Runner) createContainer(ctx context.Context, spec JobSpec, img, containerName string, env []string, logWriter io.Writer) (string, error) {
	resp, err := r.docker.ContainerCreate(ctx,
		&container.Config{
			Image:           img,
			Labels:          map[string]string{RunIDLabel: spec.RunID, RunTypeLabel: spec.RunType},
			Env:             env,
			NetworkDisabled: false, // egress needed for cloud provider APIs
			StopTimeout:     timeoutPtr(30),
		},
		&container.HostConfig{
			AutoRemove:     true,
			ReadonlyRootfs: true,
			SecurityOpt:    []string{"no-new-privileges"},
			CapDrop:        []string{"ALL"},
			Resources: container.Resources{
				Memory:   parseMemory(coalesce(spec.MemoryLimit, r.cfg.RunnerMemoryLimit)),
				NanoCPUs: parseCPU(coalesce(spec.CPULimit, r.cfg.RunnerCPULimit)),
			},
			// Tmpfs mounts use the string-options form so we can set the exec
			// flag explicitly. mount.TmpfsOptions has no field for mount flags,
			// meaning some Docker versions silently apply noexec — which
			// prevents provider binaries from being executed after download.
			Tmpfs: map[string]string{
				// Ephemeral workspace: repo clone, provider cache, plan artifact.
				"/workspace": "size=2147483648,mode=0777,exec",
				// Staging area for provider zip downloads before extraction.
				// OpenTofu writes here before moving binaries into /workspace.
				"/tmp": "size=536870912,mode=0777,exec",
				// OpenTofu/Terraform write ~/.terraform.d (credentials, plugin
				// cache config) at startup; read-only rootfs blocks this.
				"/home/runner": "size=104857600,mode=0755",
			},
			// Override with RUNNER_NETWORK env var (network must exist before first run).
			NetworkMode: container.NetworkMode(r.cfg.RunnerNetwork),
		},
		nil, nil, containerName,
	)
	if err != nil {
		logline(logWriter, "ERROR: failed to create container: %v", err)
		errStr := err.Error()
		switch {
		case strings.Contains(errStr, "No such image") || strings.Contains(errStr, "pull access denied"):
			logline(logWriter, "hint: runner image %q not present on Docker host — run: docker pull %s", img, img)
		case strings.Contains(errStr, "network") && strings.Contains(errStr, "not found"):
			logline(logWriter, "hint: Docker network %q does not exist — run: docker network create %s", r.cfg.RunnerNetwork, r.cfg.RunnerNetwork)
		}
		return "", fmt.Errorf("create container: %w", err)
	}
	return resp.ID, nil
}

// streamAndWait attaches to container logs, streams them to logWriter, then
// waits for the container to exit. Returns an error if the container exits
// non-zero or the timeout is exceeded.
//
// The run context carries the runner deadline and shutdown. River's rescue
// deadline exceeds the maximum runner timeout. Cancellation polling closes the
// reader after bounded cleanup so a live log stream cannot prevent termination.
func (r *Runner) streamAndWait(ctx context.Context, containerID string, spec JobSpec, timeoutMins int, logWriter io.Writer) (exited bool, err error) {
	runCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutMins)*time.Minute)
	defer cancel()
	logs, err := r.docker.ContainerLogs(runCtx, containerID, container.LogsOptions{ShowStdout: true, ShowStderr: true, Follow: true})
	if err != nil {
		return false, fmt.Errorf("attach logs: %w", err)
	}
	defer logs.Close()
	watcher := r.watchCancellation(runCtx, containerID, spec.RunID, spec.RunStatus, logs)
	defer watcher.join()
	// Only this goroutine writes the buffer; the watcher can close the reader.
	if _, err := stdcopy.StdCopy(logWriter, logWriter, logs); err != nil && runCtx.Err() == nil {
		slog.Warn("log stream interrupted", "run_id", spec.RunID, "err", err)
	}
	if stopped, ok := watcher.canceled(); ok {
		return stopped, ErrRunCanceled
	}
	exited, err = r.awaitExit(ctx, runCtx, containerID, timeoutMins, watcher)
	// A cancellation explains whatever the wait saw, so it wins.
	if stopped, ok := watcher.canceled(); ok {
		return stopped, ErrRunCanceled
	}
	return exited, err
}

// awaitExit waits for the container to end. ctx is the process context and
// runCtx adds the job timeout.
func (r *Runner) awaitExit(ctx, runCtx context.Context, containerID string, timeoutMins int, watcher *cancelWatch) (exited bool, err error) {
	statusCh, errCh := r.docker.ContainerWait(runCtx, containerID, container.WaitConditionNotRunning)
	select {
	case <-watcher.done:
		return false, runContextError(ctx, timeoutMins)
	case status := <-statusCh:
		if status.StatusCode != 0 {
			return true, fmt.Errorf("runner exited with code %d", status.StatusCode)
		}
		return true, nil
	case err := <-errCh:
		// The wait fails when runCtx ends; report why it ended.
		if runCtx.Err() != nil {
			return false, runContextError(ctx, timeoutMins)
		}
		return false, fmt.Errorf("container wait: %w", err)
	case <-runCtx.Done():
		return false, runContextError(ctx, timeoutMins)
	}
}
func runContextError(ctx context.Context, timeoutMins int) error {
	if ctx.Err() != nil {
		return fmt.Errorf("run aborted: server shutting down")
	}
	return fmt.Errorf("run timed out after %d minutes", timeoutMins)
}

func timeoutPtr(i int) *int { return &i }

// coalesce returns a if non-empty, otherwise b.
func coalesce(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// parseMemory converts "2g" → bytes. Returns 4 GB and logs a warning on
// invalid input so containers never run unbounded (Docker treats 0 as unlimited).
func parseMemory(s string) int64 {
	const defaultMemory = 4 * 1024 * 1024 * 1024 // 4 GB
	var val int64
	var unit string
	if n, _ := fmt.Sscanf(s, "%d%s", &val, &unit); n == 0 || val <= 0 {
		slog.Warn("invalid runner memory limit, using 2GB default", "value", s)
		return defaultMemory
	}
	switch unit {
	case "g", "G":
		return val * 1024 * 1024 * 1024
	case "m", "M":
		return val * 1024 * 1024
	default:
		slog.Warn("unrecognised memory unit, using 2GB default", "value", s)
		return defaultMemory
	}
}

// parseCPU converts "1.0" → NanoCPUs. Returns 1 CPU and logs a warning on
// invalid input so containers never run unbounded (Docker treats 0 as unlimited).
func parseCPU(s string) int64 {
	var f float64
	if n, _ := fmt.Sscanf(s, "%f", &f); n == 0 || f <= 0 {
		slog.Warn("invalid runner CPU limit, using 1.0 default", "value", s)
		return int64(1e9)
	}
	return int64(f * 1e9)
}

// oidcEnv returns cloud-provider-specific env vars for workload identity federation.
// CRUCIBLE_OIDC_TOKEN carries the raw JWT so the entrypoint can write /tmp/oidc-token
// before any cloud SDK calls — CopyToContainer cannot target tmpfs on a stopped container.
// Returns nil when OIDCToken is empty (no federation configured).
func oidcEnv(spec JobSpec) []string {
	if spec.OIDCToken == "" {
		return nil
	}
	base := []string{"CRUCIBLE_OIDC_TOKEN=" + spec.OIDCToken}
	if spec.OIDCProvider == "gcp" {
		credJSON, err := buildGCPCredentials(spec)
		if err == nil {
			base = append(base, "CRUCIBLE_OIDC_GCP_CREDENTIALS="+string(credJSON))
		}
	}
	switch spec.OIDCProvider {
	case "aws":
		return append(base,
			"AWS_WEB_IDENTITY_TOKEN_FILE=/tmp/oidc-token",
			"AWS_ROLE_ARN="+spec.AWSOIDCRoleARN,
			fmt.Sprintf("AWS_ROLE_SESSION_NAME=crucible-%s", spec.RunID[:8]),
		)
	case "gcp":
		return append(base,
			"GOOGLE_APPLICATION_CREDENTIALS=/tmp/gcp-credentials.json",
		)
	case "azure":
		return append(base,
			"AZURE_FEDERATED_TOKEN_FILE=/tmp/oidc-token",
			"AZURE_CLIENT_ID="+spec.AzureOIDCClientID,
			"AZURE_TENANT_ID="+spec.AzureOIDCTenantID,
			"AZURE_SUBSCRIPTION_ID="+spec.AzureOIDCSubscriptionID,
		)
	case "vault":
		mount := spec.VaultMount
		if mount == "" {
			mount = "jwt"
		}
		return append(base,
			"CRUCIBLE_OIDC_TOKEN_FILE=/tmp/oidc-token",
			"CRUCIBLE_OIDC_PROVIDER=vault",
			"VAULT_ADDR="+spec.VaultAddr,
			"CRUCIBLE_OIDC_VAULT_ROLE="+spec.VaultRole,
			"CRUCIBLE_OIDC_VAULT_MOUNT="+mount,
		)
	case "authentik":
		return append(base,
			"CRUCIBLE_OIDC_TOKEN_FILE=/tmp/oidc-token",
			"CRUCIBLE_OIDC_PROVIDER=authentik",
			"AUTHENTIK_URL="+spec.AuthentikURL,
			"CRUCIBLE_OIDC_AUTHENTIK_CLIENT_ID="+spec.AuthentikClientID,
		)
	case "generic":
		env := append(base,
			"CRUCIBLE_OIDC_TOKEN_FILE=/tmp/oidc-token",
			"CRUCIBLE_OIDC_PROVIDER=generic",
			"CRUCIBLE_OIDC_TOKEN_URL="+spec.GenericTokenURL,
		)
		if spec.GenericClientID != "" {
			env = append(env, "CRUCIBLE_OIDC_CLIENT_ID="+spec.GenericClientID)
		}
		if spec.GenericScope != "" {
			env = append(env, "CRUCIBLE_OIDC_SCOPE="+spec.GenericScope)
		}
		return env
	}
	return base
}

// buildGCPCredentials generates the workload identity credential config JSON
// that tells the GCP SDK how to exchange the OIDC token for a GCP access token.
func buildGCPCredentials(spec JobSpec) ([]byte, error) {
	cred := map[string]any{
		"type":                              "external_account",
		"audience":                          spec.GCPOIDCAudience,
		"subject_token_type":                "urn:ietf:params:oauth:token-type:jwt",
		"token_url":                         "https://sts.googleapis.com/v1/token",
		"service_account_impersonation_url": fmt.Sprintf("https://iamcredentials.googleapis.com/v1/projects/-/serviceAccounts/%s:generateAccessToken", spec.GCPOIDCServiceAccountEmail),
		"credential_source": map[string]any{
			"file": "/tmp/oidc-token",
		},
	}
	return json.Marshal(cred)
}
