// SPDX-License-Identifier: AGPL-3.0-or-later
// Package worker runs River workers that process infrastructure run jobs.
// Each job spawns an ephemeral Docker container, streams its logs to MinIO
// and any live SSE subscribers (via PostgreSQL NOTIFY), then updates the run status.
package worker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/ponack/crucible-iap/internal/audit"
	"github.com/ponack/crucible-iap/internal/config"
	"github.com/ponack/crucible-iap/internal/envvars"
	"github.com/ponack/crucible-iap/internal/githubapp"
	"github.com/ponack/crucible-iap/internal/notify"
	"github.com/ponack/crucible-iap/internal/oidcprovider"
	"github.com/ponack/crucible-iap/internal/policy"
	"github.com/ponack/crucible-iap/internal/policygit"
	"github.com/ponack/crucible-iap/internal/pulumistate"
	"github.com/ponack/crucible-iap/internal/queue"
	"github.com/ponack/crucible-iap/internal/runner"
	"github.com/ponack/crucible-iap/internal/runs"
	"github.com/ponack/crucible-iap/internal/secretstore"
	"github.com/ponack/crucible-iap/internal/settings"
	"github.com/ponack/crucible-iap/internal/storage"
	"github.com/ponack/crucible-iap/internal/varsets"
	"github.com/ponack/crucible-iap/internal/vault"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/riverdriver/riverpgxv5"
)

// Dispatcher manages the River worker pool.
type Dispatcher struct {
	pool     *pgxpool.Pool
	cfg      *config.Config
	runner   *runner.Runner
	storage  *storage.Client
	vault    *vault.Vault
	notifier *notify.Notifier
	queue    *queue.Client
	river    *river.Client[pgx.Tx]
}

func New(pool *pgxpool.Pool, cfg *config.Config, r *runner.Runner, s *storage.Client, v *vault.Vault, n *notify.Notifier, q *queue.Client, e *policy.Engine, oidc *oidcprovider.Provider) (*Dispatcher, error) {
	fin := runs.NewFinalizer(pool, q, n, e)
	workers := river.NewWorkers()
	river.AddWorker(workers, &RunWorker{
		pool:         pool,
		cfg:          cfg,
		runner:       r,
		storage:      s,
		vault:        v,
		notifier:     n,
		queue:        q,
		engine:       e,
		oidcProvider: oidc,
		finalizer:    fin,
	})
	river.AddWorker(workers, &ModulePublishWorker{
		pool:    pool,
		storage: s,
		vault:   v,
	})
	river.AddWorker(workers, policygit.NewPolicySyncWorker(pool, v, e))
	river.AddWorker(workers, NewValidationWorker(pool, s, v, e, n, cfg.BaseURL))
	river.AddWorker(workers, &SIEMDeliveryWorker{pool: pool, vault: v})

	rc, err := river.NewClient(riverpgxv5.New(pool), &river.Config{
		Queues: map[string]river.QueueConfig{
			river.QueueDefault: {MaxWorkers: cfg.RunnerMaxConcurrent},
		},
		Workers: workers,
	})
	if err != nil {
		return nil, fmt.Errorf("river client: %w", err)
	}

	return &Dispatcher{
		pool:     pool,
		cfg:      cfg,
		runner:   r,
		storage:  s,
		vault:    v,
		notifier: n,
		queue:    q,
		river:    rc,
	}, nil
}

// Start begins processing queued jobs. Blocks until ctx is cancelled.
func (d *Dispatcher) Start(ctx context.Context) error {
	if err := d.river.Start(ctx); err != nil {
		return fmt.Errorf("river start: %w", err)
	}
	<-ctx.Done()
	stopCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return d.river.Stop(stopCtx)
}

// RunLogChannel returns the PostgreSQL NOTIFY channel name for a run's log stream.
// The worker publishes each log line here; the API Logs handler LISTENs on it.
func RunLogChannel(runID string) string {
	return "run_log_" + strings.ReplaceAll(runID, "-", "")
}

// ── Run worker ────────────────────────────────────────────────────────────────

type logStore interface {
	PutLog(context.Context, string, []byte) error
}

// RunWorker processes a single infrastructure run job.
type RunWorker struct {
	river.WorkerDefaults[queue.RunJobArgs]
	pool         *pgxpool.Pool
	cfg          *config.Config
	runner       *runner.Runner
	storage      logStore
	vault        *vault.Vault
	notifier     *notify.Notifier
	queue        *queue.Client
	engine       *policy.Engine
	oidcProvider *oidcprovider.Provider
	finalizer    *runs.Finalizer
}

// Timeout keeps River rescue beyond the longest permitted run and a completion
// margin. A negative timeout disables execution deadlines but leaves River's
// one-hour rescue horizon in force. The runner enforces the real job timeout.
func (w *RunWorker) Timeout(*river.Job[queue.RunJobArgs]) time.Duration {
	minutes := settings.MaxJobTimeoutMinutes
	if w.cfg != nil {
		minutes = max(minutes, w.cfg.RunnerJobTimeoutMinutes)
	}
	return time.Duration(minutes+60) * time.Minute
}

func (w *RunWorker) Work(ctx context.Context, job *river.Job[queue.RunJobArgs]) error {
	args := job.Args
	orgID, runType, err := w.claim(ctx, args)
	if err != nil {
		return err
	}
	if runType == "" {
		slog.Info("stale run job ignored", "run_id", args.RunID)
		return nil
	}
	w.auditStatus(ctx, orgID, args.RunID, "preparing")
	defer func() {
		if !errors.Is(err, runner.ErrContainerRunning) {
			_, _ = w.pool.Exec(context.Background(), "SELECT pg_notify($1, $2)", RunLogChannel(args.RunID), "[DONE]")
		}
	}()
	if err = w.workClaimed(ctx, orgID, runType, args); err != nil {
		return river.JobCancel(err)
	}
	return nil
}

func (w *RunWorker) workClaimed(ctx context.Context, orgID, runType string, args queue.RunJobArgs) error {
	log := slog.With("run_id", args.RunID, "stack_id", args.StackID)
	if err := w.preflight(ctx, orgID, args); err != nil {
		return err
	}
	if runType != "apply-destroy" {
		next := "planning"
		if args.Tool == "pulumi" && runType == "apply" {
			next = "applying"
		}
		changed, err := w.transitionToExecution(ctx, orgID, args.RunID, next)
		if err != nil {
			return w.failRun(ctx, orgID, args.RunID, err)
		}
		if !changed {
			return nil
		}
	}
	// The claim has moved the run into planning/applying. Publish a
	// pending commit status for proposed runs before the runner starts.
	go w.notifier.RunStarted(context.Background(), args.RunID)

	memLimit, cpuLimit, timeoutMins := w.resolveRunnerLimits(ctx)

	// Collect all log output in memory while also broadcasting live via PG NOTIFY.
	var logBuf bytes.Buffer
	logWriter := io.MultiWriter(&logBuf, &pgNotifyWriter{pool: w.pool, runID: args.RunID})

	vcsToken, extraEnv, sources := w.loadRunEnv(ctx, log, args.StackID, args.APIURL)
	// Per-run overrides win over everything: append last so they take highest precedence.
	extraEnv = append(extraEnv, args.VarOverrides...)
	sources = append(sources, pulumistate.EnvSource{Env: args.VarOverrides})

	// Appended last so that no stack variable can unpin the run.
	pin, err := runs.PinnedCommitEnv(ctx, w.pool, args.RunID, args.Tool, runType)
	if err != nil {
		return w.refuse(ctx, log, orgID, args.RunID, fmt.Errorf("load pinned commit: %w", err))
	}
	extraEnv = append(extraEnv, pin...)

	jobToken, managed, err := w.dispatch(ctx, args, runType, timeoutMins, sources)
	if err != nil {
		return w.refuse(ctx, log, orgID, args.RunID, err)
	}
	spec := runner.JobSpec{
		RunStatus:      func(ctx context.Context) (string, error) { return runs.CurrentStatus(ctx, w.pool, args.RunID) },
		RunID:          args.RunID,
		StackID:        args.StackID,
		Tool:           args.Tool,
		ToolVersion:    args.ToolVersion,
		RunnerImage:    args.RunnerImage,
		JobToken:       jobToken,
		APIURL:         args.APIURL,
		RepoURL:        args.RepoURL,
		RepoBranch:     args.RepoBranch,
		ProjectRoot:    args.ProjectRoot,
		RunType:        runType,
		VCSToken:       vcsToken,
		ExtraEnv:       extraEnv,
		MemoryLimit:    memLimit,
		CPULimit:       cpuLimit,
		TimeoutMinutes: timeoutMins,
		ManagedPulumi:  managed,
	}
	if w.oidcProvider != nil {
		if err := w.loadOIDCSpec(ctx, log, args, &spec); err != nil {
			log.Warn("OIDC federation unavailable for this run", "err", err)
		}
	}

	runErr := w.execute(ctx, log, spec, logWriter)
	if errors.Is(runErr, runner.ErrContainerRunning) {
		log.Warn("earlier attempt container is still running; leaving it alone", "err", runErr)
		return runErr
	}

	return w.finishRunnerResult(log, orgID, args, runErr, logWriter, &logBuf)
}

func (w *RunWorker) finishRunnerResult(log *slog.Logger, orgID string, args queue.RunJobArgs, runErr error, logWriter io.Writer, logBuf *bytes.Buffer) error {
	// If the runner itself failed (not the IaC tool), append the Go-level error
	// so operators can see it in the run log rather than hunting server logs.
	if errors.Is(runErr, runner.ErrRunCanceled) {
		fmt.Fprintln(logWriter, "\n[crucible] run canceled")
	} else if runErr != nil {
		fmt.Fprintf(logWriter, "\n[crucible] run failed: %v\n", runErr)
	}

	// Use context.Background() for terminal ops — the River job context may be
	// cancelled (timeout, shutdown) even after the container exits cleanly, and
	// a cancellation here would leave the run stuck in a non-terminal status.
	bg := context.Background()

	if err := w.storage.PutLog(bg, args.RunID, logBuf.Bytes()); err != nil {
		log.Warn("failed to persist run log", "err", err)
	}

	if runErr != nil {
		if !errors.Is(runErr, runner.ErrRunCanceled) {
			go w.notifier.RunFinished(bg, args.RunID, false)
		}
		return w.failRun(bg, orgID, args.RunID, runErr)
	}

	if err := w.completeRun(bg, log, orgID, args); err != nil {
		fmt.Fprintf(logWriter, "\n[crucible] completion failed: %v\n", err)
		if storeErr := w.storage.PutLog(bg, args.RunID, logBuf.Bytes()); storeErr != nil {
			log.Warn("failed to persist completion error", "err", storeErr)
		}
		return w.failRun(bg, orgID, args.RunID, err)
	}
	return nil
}

// execute runs the job container and releases an external apply's reservation
// only when the container is known to have stopped.
func (w *RunWorker) execute(ctx context.Context, log *slog.Logger, spec runner.JobSpec, out io.Writer) error {
	stopped, err := w.runner.ExecuteConfirmed(ctx, spec, out)
	if stopped {
		w.finishDispatch(log, spec.RunID)
	}
	return err
}

// jobExpiry is when the job credential lapses, at the precision a token keeps.
func jobExpiry(timeoutMins int) time.Time {
	return time.Now().Add(time.Duration(timeoutMins+5) * time.Minute).Truncate(time.Second)
}

// dispatch authorizes the job's backend and scopes its token to this run and
// its effective execution phase.
func (w *RunWorker) dispatch(ctx context.Context, args queue.RunJobArgs, runType string, timeoutMins int,
	sources []pulumistate.EnvSource) (string, bool, error) {
	phase := runner.JobPhase(runType)
	expires := jobExpiry(timeoutMins)
	managed, err := w.authorizeBackend(ctx, args, phase, expires, sources)
	if err != nil {
		return "", false, err
	}
	token, err := w.issueJobToken(args.RunID, args.StackID, phase, expires, managed)
	if err != nil {
		w.finishDispatch(slog.Default(), args.RunID) // nothing was launched
		return "", false, fmt.Errorf("issue job token: %w", err)
	}
	return token, managed, nil
}

// refuse ends a run that may not start and leaves the reason in its log.
func (w *RunWorker) refuse(ctx context.Context, log *slog.Logger, orgID, runID string, cause error) error {
	go w.notifier.RunFinished(context.Background(), runID, false)
	if err := pulumistate.MarkRefused(ctx, w.pool, runID); err != nil {
		log.Warn("failed to mark the refused run", "err", err)
	}
	line := []byte("[crucible] run not started: " + cause.Error() + "\n")
	_, _ = (&pgNotifyWriter{pool: w.pool, runID: runID}).Write(line)
	if err := w.storage.PutLog(ctx, runID, line); err != nil {
		log.Warn("failed to persist run log", "err", err)
	}
	return w.failRun(ctx, orgID, runID, cause)
}

// authorizeBackend reports whether a Pulumi job uses Crucible-held state.
func (w *RunWorker) authorizeBackend(ctx context.Context, args queue.RunJobArgs, phase string, expires time.Time,
	sources []pulumistate.EnvSource) (bool, error) {
	if args.Tool != "pulumi" {
		return false, nil
	}
	selection, err := pulumistate.Select(sources...)
	if err != nil {
		return false, err
	}
	return pulumistate.PrepareDispatch(ctx, w.pool, pulumistate.Dispatch{
		StackID: args.StackID, RunID: args.RunID, Phase: phase, Selection: selection, Expires: expires,
	})
}

func (w *RunWorker) finishDispatch(log *slog.Logger, runID string) {
	if err := pulumistate.FinishDispatch(context.Background(), w.pool, runID); err != nil {
		log.Warn("failed to release the Pulumi apply reservation", "err", err)
	}
}

// claim atomically consumes permission for this run phase, before any side effects.
func (w *RunWorker) claim(ctx context.Context, args queue.RunJobArgs) (string, string, error) {
	var orgID, original string
	err := w.pool.QueryRow(ctx, `
  UPDATE runs r SET status = 'preparing', started_at = COALESCE(r.started_at, now())
  FROM stacks s WHERE r.id = $1 AND r.stack_id = $2 AND s.id = r.stack_id
  AND (($3 = 'apply' AND r.status = 'confirmed' AND r.approved_at IS NOT NULL)
       OR ($3 <> 'apply' AND r.status = 'queued'))
  RETURNING s.org_id, r.type
 `, args.RunID, args.StackID, args.RunType).Scan(&orgID, &original)
	if err == pgx.ErrNoRows {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	return orgID, runner.ExecutionRunType(args.Tool, args.RunType, original), nil
}

func (w *RunWorker) preflight(ctx context.Context, orgID string, args queue.RunJobArgs) error {
	// Load orgID once — needed for audit events throughout the job lifecycle.
	var isLocked bool
	var lockReason *string
	if err := w.pool.QueryRow(ctx, `SELECT is_locked, lock_reason FROM stacks WHERE id = $1`, args.StackID).Scan(&isLocked, &lockReason); err != nil {
		return w.failRun(ctx, "", args.RunID, fmt.Errorf("load stack: %w", err))
	}

	if isLocked {
		msg := "stack is locked"
		if lockReason != nil && *lockReason != "" {
			msg += ": " + *lockReason
		}
		return w.failRun(ctx, orgID, args.RunID, fmt.Errorf("%s", msg))
	}

	var maxConcurrent *int
	var activeRuns int
	err := w.pool.QueryRow(ctx, `
		SELECT max_concurrent_runs,
		       (SELECT COUNT(*) FROM runs
		        WHERE stack_id = $1 AND id != $2
		        AND status NOT IN ('finished','failed','canceled','discarded'))
		FROM stacks WHERE id = $1
	`, args.StackID, args.RunID).Scan(&maxConcurrent, &activeRuns)
	if err != nil {
		return w.failRun(ctx, orgID, args.RunID, fmt.Errorf("load stack concurrency: %w", err))
	}
	if maxConcurrent != nil && activeRuns >= *maxConcurrent {
		return w.failRun(ctx, orgID, args.RunID, fmt.Errorf("stack concurrency cap (%d) reached", *maxConcurrent))
	}

	return nil
}

// transitionToExecution can only advance a claimed run that was not canceled.
func (w *RunWorker) transitionToExecution(ctx context.Context, orgID, runID, status string) (bool, error) {
	return w.setStatus(ctx, orgID, runID, status)
}

// loadRunEnv gathers all env vars for a run job, logging warnings for non-fatal
// failures so the job continues even when an optional source is unavailable.
// Merge order: external secrets → remote state → built-in (last wins).
func (w *RunWorker) loadRunEnv(ctx context.Context, log *slog.Logger, stackID, apiURL string) (vcsToken string, extraEnv []string, sources []pulumistate.EnvSource) {
	vcsToken, err := secretstore.LoadVCSToken(ctx, w.pool, w.vault, stackID)
	if err != nil {
		log.Warn("failed to load VCS token", "err", err)
	}
	// A stack bound to a GitHub App installation clones with a freshly minted
	// installation token; on failure it keeps the PAT integration's token.
	if tok, err := githubapp.CloneToken(ctx, w.pool, w.vault, stackID); err != nil {
		log.Warn("failed to mint GitHub App clone token; using PAT if any", "err", err)
	} else if tok != "" {
		vcsToken = tok
	}
	storeEnv, err := secretstore.LoadForStack(ctx, w.pool, w.vault, stackID)
	if err != nil {
		log.Warn("failed to load external secret store", "err", err)
	}
	sources = append(sources, pulumistate.EnvSource{Env: storeEnv, Err: err})
	varSetEnv, err := varsets.LoadForStack(ctx, w.pool, w.vault, stackID)
	if err != nil {
		log.Warn("failed to load variable sets", "err", err)
	}
	sources = append(sources, pulumistate.EnvSource{Env: varSetEnv, Err: err})
	builtinEnv, err := envvars.LoadForStack(ctx, w.pool, w.vault, stackID)
	if err != nil {
		log.Warn("failed to load stack env vars", "err", err)
	}
	sources = append(sources, pulumistate.EnvSource{Env: builtinEnv, Err: err})
	remoteStateEnv, err := loadRemoteStateEnv(ctx, w.pool, w.vault, stackID, apiURL)
	if err != nil {
		log.Warn("failed to load remote state sources", "err", err)
	}
	hookEnv := w.loadHookEnv(ctx, log, stackID)
	infracostEnv := w.loadInfracostEnv(ctx, log)
	scanEnv := w.loadScanEnv(ctx, log)
	// Merge order: external secrets → variable sets → remote state → stack env vars → hooks → infracost → scan (last wins).
	return vcsToken, append(append(append(append(append(append(storeEnv, varSetEnv...), remoteStateEnv...), builtinEnv...), hookEnv...), infracostEnv...), scanEnv...), sources
}

// loadInfracostEnv injects INFRACOST_API_KEY (and optionally
// INFRACOST_PRICING_API_ENDPOINT) when configured in system settings.
func (w *RunWorker) loadInfracostEnv(ctx context.Context, log *slog.Logger) []string {
	apiKey, endpoint, err := settings.LoadInfracost(ctx, w.pool)
	if err != nil {
		log.Warn("failed to load infracost settings", "err", err)
		return nil
	}
	var env []string
	if apiKey != "" {
		env = append(env, "INFRACOST_API_KEY="+apiKey)
	}
	if endpoint != "" {
		env = append(env, "INFRACOST_PRICING_API_ENDPOINT="+endpoint)
	}
	return env
}

// loadScanEnv injects CRUCIBLE_SCAN_TOOL and CRUCIBLE_SCAN_SEVERITY_THRESHOLD
// when IaC security scanning is configured in system settings.
func (w *RunWorker) loadScanEnv(ctx context.Context, log *slog.Logger) []string {
	tool, threshold, err := settings.LoadScanSettings(ctx, w.pool)
	if err != nil {
		log.Warn("failed to load scan settings", "err", err)
		return nil
	}
	if tool == "" || tool == "none" {
		return nil
	}
	return []string{
		"CRUCIBLE_SCAN_TOOL=" + tool,
		"CRUCIBLE_SCAN_SEVERITY_THRESHOLD=" + threshold,
	}
}

// loadHookEnv queries the stack's lifecycle hook scripts and returns them as
// CRUCIBLE_HOOK_* env vars for the runner entrypoint to execute.
func (w *RunWorker) loadHookEnv(ctx context.Context, log *slog.Logger, stackID string) []string {
	var prePlan, postPlan, preApply, postApply *string
	if err := w.pool.QueryRow(ctx, `
		SELECT pre_plan_hook, post_plan_hook, pre_apply_hook, post_apply_hook
		FROM stacks WHERE id = $1
	`, stackID).Scan(&prePlan, &postPlan, &preApply, &postApply); err != nil {
		log.Warn("failed to load stack hooks", "err", err)
		return nil
	}
	var env []string
	for _, pair := range []struct {
		key string
		val *string
	}{
		{"CRUCIBLE_HOOK_PRE_PLAN", prePlan},
		{"CRUCIBLE_HOOK_POST_PLAN", postPlan},
		{"CRUCIBLE_HOOK_PRE_APPLY", preApply},
		{"CRUCIBLE_HOOK_POST_APPLY", postApply},
	} {
		if pair.val != nil && *pair.val != "" {
			env = append(env, pair.key+"="+*pair.val)
		}
	}
	return env
}

// resolveRunnerLimits returns effective resource limits, preferring DB settings
// over the env-config defaults so operators can tune without restarting.
func (w *RunWorker) resolveRunnerLimits(ctx context.Context) (memLimit, cpuLimit string, timeoutMins int) {
	memLimit, cpuLimit, timeoutMins = w.cfg.RunnerMemoryLimit, w.cfg.RunnerCPULimit, w.cfg.RunnerJobTimeoutMinutes
	sysSettings, err := settings.Load(ctx, w.pool, w.cfg)
	if err != nil {
		slog.Warn("failed to load system settings, using env defaults", "err", err)
		return
	}
	return sysSettings.RunnerMemoryLimit, sysSettings.RunnerCPULimit, sysSettings.RunnerJobTimeoutMins
}

func (w *RunWorker) completeRun(ctx context.Context, log *slog.Logger, orgID string, args queue.RunJobArgs) error {
	return w.finalizer.Complete(ctx, log, orgID, args)
}

func (w *RunWorker) setStatus(ctx context.Context, orgID, runID, status string) (bool, error) {
	return w.finalizer.SetStatus(ctx, orgID, runID, status)
}

func (w *RunWorker) failRun(ctx context.Context, orgID, runID string, cause error) error {
	return w.finalizer.Fail(ctx, orgID, runID, cause)
}

// loadRemoteStateEnv queries the remote-state sources for stackID and returns
// env var pairs (KEY=value) that the runner can use to access each source stack's
// HTTP state backend. Var names follow CRUCIBLE_REMOTE_STATE_<SLUG>_{ADDRESS,USERNAME,PASSWORD}.
func loadRemoteStateEnv(ctx context.Context, pool *pgxpool.Pool, v *vault.Vault, stackID, apiURL string) ([]string, error) {
	rows, err := pool.Query(ctx, `
		SELECT r.source_stack_id, s.slug, r.token_id, r.token_secret_enc
		FROM stack_remote_state_sources r
		JOIN stacks s ON s.id = r.source_stack_id
		WHERE r.stack_id = $1
	`, stackID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var env []string
	for rows.Next() {
		var srcID, slug, tokenID string
		var encSecret []byte
		if err := rows.Scan(&srcID, &slug, &tokenID, &encSecret); err != nil {
			continue
		}
		rawSecret, err := v.Decrypt(srcID, encSecret)
		if err != nil {
			slog.Warn("remote state: failed to decrypt token secret", "source_stack_id", srcID, "err", err)
			continue
		}
		prefix := "CRUCIBLE_REMOTE_STATE_" + strings.ToUpper(strings.ReplaceAll(slug, "-", "_"))
		env = append(env,
			prefix+"_ADDRESS="+apiURL+"/api/v1/state/"+srcID,
			prefix+"_USERNAME="+tokenID,
			prefix+"_PASSWORD="+string(rawSecret),
		)
	}
	return env, nil
}

func (w *RunWorker) issueJobToken(runID, stackID, phase string, expires time.Time, managed bool) (string, error) {
	now := time.Now()
	claims := jwt.MapClaims{
		"run_id":   runID,
		"stack_id": stackID,
		"iss":      "crucible",
		"aud":      []string{"runner"},
		"phase":    phase,
		"iat":      now.Unix(),
		"exp":      expires.Unix(),
	}
	if managed {
		claims["pulumi_managed"] = true
	}
	return jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte(w.cfg.SecretKey))
}

// ── PG NOTIFY log writer ──────────────────────────────────────────────────────

// pgNotifyWriter broadcasts log lines to live SSE subscribers via PostgreSQL NOTIFY.
// Each complete line is published as a notification on channel RunLogChannel(runID).
// Subscribers (API Logs SSE handlers) LISTEN on the same channel.
// The pg_notify payload limit is 8000 bytes; longer lines are truncated.
type pgNotifyWriter struct {
	pool  *pgxpool.Pool
	runID string
	buf   bytes.Buffer
}

func (w *pgNotifyWriter) Write(p []byte) (int, error) {
	w.buf.Write(p)
	channel := RunLogChannel(w.runID)
	for {
		line, err := w.buf.ReadString('\n')
		if line != "" {
			payload := strings.TrimRight(line, "\n")
			if len(payload) > 7887 {
				// Backtrack to a valid UTF-8 character boundary before truncating.
				end := 7887
				for end > 0 && payload[end]&0xC0 == 0x80 {
					end--
				}
				payload = payload[:end] + "...[truncated]"
			}
			_, _ = w.pool.Exec(context.Background(), "SELECT pg_notify($1, $2)", channel, payload)
		}
		if err != nil {
			if line != "" {
				w.buf.WriteString(line) // put incomplete line back
			}
			break
		}
	}
	return len(p), nil
}

// oidcFields holds the raw DB values for an OIDC federation config.
type oidcFields struct {
	provider          string
	awsRoleARN        *string
	gcpAudience       *string
	gcpSA             *string
	azureTenant       *string
	azureClient       *string
	azureSubscription *string
	vaultAddr         *string
	vaultRole         *string
	vaultMount        *string
	authentikURL      *string
	authentikCID      *string
	genericTokenURL   *string
	genericCID        *string
	genericScope      *string
	audienceOverride  *string
}

func (f *oidcFields) scanDest() []any {
	return []any{
		&f.provider,
		&f.awsRoleARN,
		&f.gcpAudience, &f.gcpSA,
		&f.azureTenant, &f.azureClient, &f.azureSubscription,
		&f.vaultAddr, &f.vaultRole, &f.vaultMount,
		&f.authentikURL, &f.authentikCID,
		&f.genericTokenURL, &f.genericCID, &f.genericScope,
		&f.audienceOverride,
	}
}

// applyOIDCToSpec copies oidcFields into the runner JobSpec — no branching on field presence.
func applyOIDCToSpec(f oidcFields, token string, spec *runner.JobSpec) {
	spec.OIDCToken = token
	spec.OIDCProvider = f.provider
	spec.AWSOIDCRoleARN = derefStr(f.awsRoleARN)
	spec.GCPOIDCAudience = derefStr(f.gcpAudience)
	spec.GCPOIDCServiceAccountEmail = derefStr(f.gcpSA)
	spec.AzureOIDCTenantID = derefStr(f.azureTenant)
	spec.AzureOIDCClientID = derefStr(f.azureClient)
	spec.AzureOIDCSubscriptionID = derefStr(f.azureSubscription)
	spec.VaultAddr = derefStr(f.vaultAddr)
	spec.VaultRole = derefStr(f.vaultRole)
	spec.VaultMount = derefStr(f.vaultMount)
	spec.AuthentikURL = derefStr(f.authentikURL)
	spec.AuthentikClientID = derefStr(f.authentikCID)
	spec.GenericTokenURL = derefStr(f.genericTokenURL)
	spec.GenericClientID = derefStr(f.genericCID)
	spec.GenericScope = derefStr(f.genericScope)
}

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// loadOIDCSpec fetches the stack's cloud OIDC config, issues a JWT, and populates
// the OIDC-related fields on spec. Non-fatal: caller logs and continues without OIDC.
func (w *RunWorker) loadOIDCSpec(ctx context.Context, log *slog.Logger, args queue.RunJobArgs, spec *runner.JobSpec) error {
	cfg, fromOrg, err := w.fetchOIDCFields(ctx, args.StackID)
	if err != nil || cfg.provider == "" {
		return nil // no OIDC config anywhere — not an error
	}
	if fromOrg {
		log.Info("using org-level OIDC default", "provider", cfg.provider)
	}

	audience := defaultAudience(cfg.provider, w.oidcProvider.Issuer())
	if cfg.audienceOverride != nil && *cfg.audienceOverride != "" {
		audience = *cfg.audienceOverride
	}

	var stackSlug, orgID string
	_ = w.pool.QueryRow(ctx, `SELECT slug FROM stacks WHERE id = $1`, args.StackID).Scan(&stackSlug)
	_ = w.pool.QueryRow(ctx, `SELECT org_id FROM stacks WHERE id = $1`, args.StackID).Scan(&orgID)

	claims := oidcprovider.TokenClaims{
		StackID:   args.StackID,
		StackSlug: stackSlug,
		OrgID:     orgID,
		RunID:     args.RunID,
		RunType:   args.RunType,
		Branch:    args.RepoBranch,
		Trigger:   "run",
	}
	claims.Audience = []string{audience}
	claims.Subject = "stack:" + stackSlug

	token, err := w.oidcProvider.IssueToken(claims, time.Hour)
	if err != nil {
		return fmt.Errorf("issue OIDC token: %w", err)
	}

	applyOIDCToSpec(cfg, token, spec)
	log.Info("OIDC federation enabled", "provider", cfg.provider, "stack_slug", stackSlug)
	return nil
}

// fetchOIDCFields tries the per-stack config first, then falls back to the org-level default.
// Returns (fields, fromOrg, err). err is non-nil only for unexpected DB failures;
// a missing config returns (zero, false, nil).
func (w *RunWorker) fetchOIDCFields(ctx context.Context, stackID string) (oidcFields, bool, error) {
	var f oidcFields
	err := w.pool.QueryRow(ctx, `
		SELECT provider,
		       aws_role_arn,
		       gcp_workload_identity_audience, gcp_service_account_email,
		       azure_tenant_id, azure_client_id, azure_subscription_id,
		       vault_addr, vault_role, vault_mount,
		       authentik_url, authentik_client_id,
		       generic_token_url, generic_client_id, generic_scope,
		       audience_override
		FROM stack_cloud_oidc WHERE stack_id = $1
	`, stackID).Scan(f.scanDest()...)
	if err == nil {
		return f, false, nil
	}

	// No per-stack row — try org-level default.
	err = w.pool.QueryRow(ctx, `
		SELECT NULLIF(oidc_provider,''),
		       NULLIF(oidc_aws_role_arn,''),
		       NULLIF(oidc_gcp_audience,''), NULLIF(oidc_gcp_service_account_email,''),
		       NULLIF(oidc_azure_tenant_id,''), NULLIF(oidc_azure_client_id,''),
		       NULLIF(oidc_azure_subscription_id,''),
		       NULLIF(oidc_vault_addr,''), NULLIF(oidc_vault_role,''),
		       NULLIF(oidc_vault_mount,''),
		       NULLIF(oidc_authentik_url,''), NULLIF(oidc_authentik_client_id,''),
		       NULLIF(oidc_generic_token_url,''), NULLIF(oidc_generic_client_id,''),
		       NULLIF(oidc_generic_scope,''),
		       NULLIF(oidc_audience_override,'')
		FROM system_settings WHERE id = true
	`).Scan(f.scanDest()...)
	if err != nil {
		return oidcFields{}, false, nil
	}
	return f, true, nil
}

func defaultAudience(provider, issuer string) string {
	switch provider {
	case "aws":
		return "sts.amazonaws.com"
	case "gcp":
		return issuer
	case "azure":
		return "api://AzureADTokenExchange"
	// Self-hosted providers use the issuer URL as audience by convention.
	// The operator configures the IdP to accept tokens with this audience.
	case "vault", "authentik", "generic":
		return issuer
	}
	return issuer
}

func (w *RunWorker) auditStatus(ctx context.Context, orgID, runID, status string) {
	audit.Record(ctx, w.pool, audit.Event{ActorType: "runner", Action: "run." + status, ResourceID: runID, ResourceType: "run", OrgID: orgID})
}
