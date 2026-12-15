// SPDX-License-Identifier: AGPL-3.0-or-later

package pulumistate

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/ponack/crucible-iap/internal/audit"
	"github.com/ponack/crucible-iap/internal/storage"
)

type LegacyReader interface {
	ReadLegacyPulumi(context.Context, string, int64) (*storage.LegacyPulumiObject, error)
}

type LegacyAdopter struct {
	pool        *pgxpool.Pool
	reader      LegacyReader
	appendAudit func(context.Context, pgx.Tx, audit.Event) (int64, error)
}

func NewLegacyAdopter(pool *pgxpool.Pool, reader LegacyReader) *LegacyAdopter {
	return &LegacyAdopter{pool: pool, reader: reader, appendAudit: audit.Append}
}

type legacyOutcome string

const (
	legacyReviewRequired legacyOutcome = "review_required"
	legacyMissingHistory legacyOutcome = "missing_history"
	legacyCorrupt        legacyOutcome = "corrupt"
	legacyUnavailable    legacyOutcome = "unavailable"
)

type legacyCandidate struct {
	Key          string
	Scoped       bool
	Disposition  string
	SHA256       string
	LastModified time.Time
	VersionID    string
	ETag         string
	deployment   json.RawMessage
	resources    int
	pending      int
}

type legacyEvidence struct {
	Project            string
	Name               string
	Candidates         []legacyCandidate
	ExpectedRevision   *int64
	HistoryAt          *time.Time
	MutationAt         *time.Time
	StartEmptyAt       *time.Time
	ExternalAt         *time.Time
	BackendConfirmedAt *time.Time
	ExternalConfigured bool
	CustomConfigured   bool
	// UnprovenName is set for a job whose dispatch did not record that it uses
	// the default stack name, so it cannot adopt without an administrator.
	UnprovenName bool
}

type legacyDecision struct {
	Outcome  legacyOutcome
	Evidence legacyEvidence
}

func (d *legacyDecision) Error() string {
	switch d.Outcome {
	case legacyMissingHistory:
		return "managed Pulumi state is missing; review recovery on the stack's State tab"
	case legacyCorrupt:
		return "legacy Pulumi state cannot be validated; review recovery on the stack's State tab"
	case legacyUnavailable:
		return "legacy Pulumi state cannot be checked; retry or review storage access on the stack's State tab"
	default:
		return "legacy Pulumi state needs administrator review on the stack's State tab"
	}
}

func (d *legacyDecision) status() int {
	if d.Outcome == legacyUnavailable {
		return http.StatusServiceUnavailable
	}
	return http.StatusConflict
}

// examine reads all possible keys to detect ambiguity. Keep deployment bytes
// only for a sole auto-adoption candidate or an explicitly retained key.
func (a *LegacyAdopter) examine(ctx context.Context, project, name, retainKey string) ([]legacyCandidate, error) {
	if !isName(project) || !isName(name) {
		return nil, ErrInvalidDeployment
	}
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	scoped := ".pulumi/stacks/" + project + "/" + name + ".json"
	unscoped := ".pulumi/stacks/" + name + ".json"
	keys := []string{scoped, scoped + ".gz", unscoped, unscoped + ".gz"}
	candidates := make([]legacyCandidate, 0, len(keys))
	sole := -1
	for i, key := range keys {
		c := a.examineKey(ctx, key, project, name, i < 2)
		switch {
		case retainKey != "" && c.Key == retainKey:
		case retainKey != "":
			c.deployment = nil
		case c.Disposition == "eligible" && sole == -1:
			sole = i
		case c.Disposition == "eligible":
			if sole >= 0 {
				candidates[sole].deployment = nil
				sole = -2
			}
			c.deployment = nil
		}
		candidates = append(candidates, c)
	}
	return candidates, nil
}

func (a *LegacyAdopter) examineKey(ctx context.Context, key, project, name string, scoped bool) legacyCandidate {
	c := legacyCandidate{Key: key, Scoped: scoped, Disposition: "absent"}
	if a.reader == nil {
		c.Disposition = "unavailable"
		return c
	}
	obj, err := a.reader.ReadLegacyPulumi(ctx, key, maxBodyBytes)
	switch {
	case errors.Is(err, storage.ErrLegacyPulumiTooLarge):
		c.Disposition = "corrupt"
	case err != nil:
		c.Disposition = "unavailable"
	case obj != nil:
		c.LastModified, c.VersionID, c.ETag = obj.LastModified, obj.VersionID, obj.ETag
		hash := sha256.Sum256(obj.Data)
		c.SHA256 = hex.EncodeToString(hash[:])
		raw, resources, pending, err := decodeLegacy(obj.Data, strings.HasSuffix(key, ".gz"), project, name)
		if err != nil {
			c.Disposition = "corrupt"
		} else {
			c.Disposition, c.deployment, c.resources, c.pending = "eligible", raw, resources, pending
		}
	}
	return c
}

func decodeLegacy(data []byte, compressed bool, project, name string) (json.RawMessage, int, int, error) {
	if len(data) > maxBodyBytes {
		return nil, 0, 0, ErrInvalidDeployment
	}
	if compressed {
		r, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return nil, 0, 0, ErrInvalidDeployment
		}
		defer r.Close()
		data, err = io.ReadAll(io.LimitReader(r, maxBodyBytes+1))
		if err != nil || len(data) > maxBodyBytes {
			return nil, 0, 0, ErrInvalidDeployment
		}
	}
	var file struct {
		Version    int `json:"version"`
		Checkpoint struct {
			Stack  string          `json:"stack"`
			Latest json.RawMessage `json:"latest"`
		} `json:"checkpoint"`
	}
	if json.Unmarshal(data, &file) != nil || file.Version != 3 || !isLegacyReference(file.Checkpoint.Stack, project, name) {
		return nil, 0, 0, ErrInvalidDeployment
	}
	resources, pending, err := validateDeployment(file.Checkpoint.Latest, project, name)
	if err != nil {
		return nil, 0, 0, err
	}
	return file.Checkpoint.Latest, resources, pending, nil
}

func isLegacyReference(ref, project, name string) bool {
	parts := strings.Split(ref, "/")
	switch len(parts) {
	case 1:
		return ref == name
	case 3:
		return isName(parts[0]) && parts[1] == project && parts[2] == name
	default:
		return false
	}
}

func belongsToStack(urn, project, name string) bool {
	tokens := strings.SplitN(urn, "::", 4)
	return len(tokens) == 4 && tokens[0] == "urn:pulumi:"+name &&
		tokens[1] == project && tokens[2] != "" && tokens[3] != ""
}

func validateDeployment(raw json.RawMessage, project, name string) (int, int, error) {
	type resource struct {
		URN string `json:"urn"`
	}
	var deployment struct {
		Resources []resource `json:"resources"`
		Pending   []struct {
			Resource resource `json:"resource"`
			Type     string   `json:"type"`
		} `json:"pending_operations"`
		Secrets json.RawMessage `json:"secrets_providers"`
	}
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' || json.Unmarshal(raw, &deployment) != nil {
		return 0, 0, ErrInvalidDeployment
	}
	if len(deployment.Secrets) != 0 && !bytes.Equal(deployment.Secrets, []byte("null")) {
		if _, err := initialProvider(deployment.Secrets); err != nil {
			return 0, 0, err
		}
	}
	for _, r := range deployment.Resources {
		if !belongsToStack(r.URN, project, name) {
			return 0, 0, ErrInvalidDeployment
		}
	}
	for _, op := range deployment.Pending {
		if op.Type == "" || !belongsToStack(op.Resource.URN, project, name) {
			return 0, 0, ErrInvalidDeployment
		}
	}
	return len(deployment.Resources), len(deployment.Pending), nil
}

func loadLegacyEvidence(ctx context.Context, tx pgx.Tx, orgID, stackID, runID, project, name string) (legacyEvidence, error) {
	ev := legacyEvidence{Project: project, Name: name}
	var customConfigured bool
	err := tx.QueryRow(ctx, `
		SELECT pulumi_start_empty_at, pulumi_external_backend_at, pulumi_backend_confirmed_at,
		       EXISTS (
			 SELECT 1 FROM stack_env_vars WHERE stack_id = s.id AND org_id = s.org_id AND name = 'PULUMI_BACKEND_URL'
			 UNION ALL
			 SELECT 1 FROM stack_variable_sets svs JOIN variable_set_vars v ON v.variable_set_id = svs.variable_set_id
			 WHERE svs.stack_id = s.id AND svs.org_id = s.org_id AND v.org_id = s.org_id AND v.name = 'PULUMI_BACKEND_URL'
		       ),
		       EXISTS (
			 SELECT 1 FROM stack_env_vars WHERE stack_id = s.id AND org_id = s.org_id AND name = 'CRUCIBLE_PULUMI_STACK'
			 UNION ALL
			 SELECT 1 FROM stack_variable_sets svs JOIN variable_set_vars v ON v.variable_set_id = svs.variable_set_id
			 WHERE svs.stack_id = s.id AND svs.org_id = s.org_id AND v.org_id = s.org_id AND v.name = 'CRUCIBLE_PULUMI_STACK'
		       )
		FROM stacks s WHERE s.id = $1 AND s.org_id = $2 AND s.tool = 'pulumi'
	`, stackID, orgID).Scan(&ev.StartEmptyAt, &ev.ExternalAt, &ev.BackendConfirmedAt, &ev.ExternalConfigured, &customConfigured)
	if err != nil {
		return ev, err
	}
	ev.CustomConfigured = customConfigured
	err = tx.QueryRow(ctx, `
		SELECT max(GREATEST(started_at, finished_at, approved_at)) FILTER (
		          WHERE (finished_at IS NOT NULL OR status IN ('finished', 'failed', 'canceled', 'discarded'))
		            AND (started_at IS NOT NULL OR approved_at IS NOT NULL OR status = 'finished')
		       ),
		       max(CASE WHEN type IN ('tracked', 'destroy') THEN
			 COALESCE(approved_at, CASE WHEN status IN ('finished', 'failed', 'canceled') AND started_at IS NOT NULL
			                            THEN GREATEST(started_at, finished_at) END)
		       END)
		FROM runs r WHERE stack_id = $1 AND ($2::uuid IS NULL OR id <> $2)
		  AND (pulumi_blocked_at IS NULL OR EXISTS (
			SELECT 1 FROM pulumi_updates u WHERE u.run_id = r.id AND NOT u.dry_run))
	`, stackID, nullableRunID(runID)).Scan(&ev.HistoryAt, &ev.MutationAt)
	return ev, err
}

func nullableRunID(id string) *string {
	if id == "" {
		return nil
	}
	return &id
}

func decideLegacy(ev legacyEvidence, stackID string) (*legacyCandidate, legacyOutcome) {
	candidate, valid, outcome := surveyLegacy(ev.Candidates)
	switch {
	case outcome != "":
		return nil, outcome
	case valid > 0:
		if valid != 1 || legacyDoubtful(ev, stackID, candidate.LastModified) {
			return nil, legacyReviewRequired
		}
		return candidate, ""
	case ev.HistoryAt != nil && (ev.StartEmptyAt == nil || !ev.StartEmptyAt.After(*ev.HistoryAt)):
		return nil, legacyMissingHistory
	default:
		return nil, ""
	}
}

// surveyLegacy counts usable candidates. An unreadable key outranks a corrupt
// one, and either blocks the stack whatever else was found.
func surveyLegacy(candidates []legacyCandidate) (sole *legacyCandidate, valid int, outcome legacyOutcome) {
	for i := range candidates {
		switch c := &candidates[i]; c.Disposition {
		case "unavailable":
			outcome = legacyUnavailable
		case "corrupt":
			if outcome == "" {
				outcome = legacyCorrupt
			}
		case "eligible":
			valid++
			sole = c
		}
	}
	return sole, valid, outcome
}

// legacyDoubtful reports whether a sole candidate still needs an administrator:
// a non-default name, another backend, or a mutation newer than the object.
func legacyDoubtful(ev legacyEvidence, stackID string, modified time.Time) bool {
	return ev.Name != "crucible-"+stackID || ev.CustomConfigured || ev.UnprovenName ||
		ev.ExternalConfigured || ev.ExternalAt != nil || ev.BackendConfirmedAt != nil ||
		(ev.MutationAt != nil && ev.MutationAt.After(modified))
}

// resolveStack serves both select and direct init. The same stack lock guards
// legacy resolution, initialization and checkpoint writers.
func (a *LegacyAdopter) resolveStack(ctx context.Context, job *jobIdentity, orgID, project, name string, initialize bool, initial json.RawMessage) (State, error) {
	tx, err := a.pool.Begin(ctx)
	if err != nil {
		return State{}, err
	}
	defer tx.Rollback(ctx)
	if err := lockDispatched(ctx, tx, job); err != nil {
		return State{}, err
	}
	state, err := loadStateForAdoption(ctx, tx, job.StackID)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return State{}, err
	}
	exists := err == nil
	if exists && (state.Revision > 0 || (state.Project == project && state.Name == name)) {
		return committedState(state, project, name, initialize)
	}

	var revision *int64
	if exists {
		revision = &state.Revision
	}
	ev, err := a.gather(ctx, tx, orgID, job, project, name, revision)
	if err != nil {
		return State{}, err
	}
	candidate, outcome, err := decideFirstRun(ctx, tx, orgID, job.StackID, ev, initialize)
	if err != nil {
		return State{}, err
	}
	switch {
	case outcome != "":
		return State{}, blockLegacy(ctx, tx, orgID, job, &legacyDecision{Outcome: outcome, Evidence: ev})
	case candidate != nil:
		return a.adopt(ctx, tx, orgID, job.StackID, ev, *candidate, initialize)
	case !initialize:
		return State{}, ErrNotFound
	default:
		return startManaged(ctx, tx, orgID, job.StackID, ev, initial)
	}
}

// gather collects what a first-run decision rests on: stack history and a
// fresh lookup of the old store.
func (a *LegacyAdopter) gather(ctx context.Context, tx pgx.Tx, orgID string, job *jobIdentity, project, name string, revision *int64) (legacyEvidence, error) {
	ev, err := loadLegacyEvidence(ctx, tx, orgID, job.StackID, job.RunID, project, name)
	if err != nil {
		return ev, err
	}
	if err := tx.QueryRow(ctx, `SELECT pulumi_custom_stack_name IS DISTINCT FROM false FROM runs WHERE id = $1`,
		job.RunID).Scan(&ev.UnprovenName); err != nil {
		return ev, err
	}
	ev.ExpectedRevision = revision
	ev.Candidates, err = a.examine(ctx, project, name, "")
	return ev, err
}

// decideFirstRun also sends an already consumed object to review, and holds an
// init of a previously run stack to the administrator's exact decision.
func decideFirstRun(ctx context.Context, tx pgx.Tx, orgID, stackID string, ev legacyEvidence, initialize bool) (*legacyCandidate, legacyOutcome, error) {
	candidate, outcome := decideLegacy(ev, stackID)
	if candidate == nil {
		if outcome != "" || !initialize || ev.HistoryAt == nil {
			return nil, outcome, nil
		}
		approved, err := startEmptyApproved(ctx, tx, orgID, stackID, ev)
		if !approved {
			outcome = legacyMissingHistory
		}
		return nil, outcome, err
	}
	claimed, err := legacyClaimed(ctx, tx, stackID, candidate.Key)
	if claimed {
		return nil, legacyReviewRequired, nil
	}
	return candidate, outcome, err
}

// committedState answers from an existing row without consulting the old store.
func committedState(state State, project, name string, initialize bool) (State, error) {
	switch {
	case state.Project != project || state.Name != name:
		return State{}, ErrDifferentStackIdentity
	case initialize:
		return State{}, ErrExists
	default:
		return state, nil
	}
}

// blockLegacy commits the review before reporting the refusal.
func blockLegacy(ctx context.Context, tx pgx.Tx, orgID string, job *jobIdentity, d *legacyDecision) error {
	if err := recordReview(ctx, tx, orgID, job, d); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	return d
}

// adopt commits the candidate. An init request still reports ErrExists,
// because the stack now exists, but only after the adoption is durable.
func (a *LegacyAdopter) adopt(ctx context.Context, tx pgx.Tx, orgID, stackID string, ev legacyEvidence, c legacyCandidate, initialize bool) (State, error) {
	state, err := saveLegacyAdoption(ctx, tx, orgID, stackID, ev.Project, ev.Name, c)
	if err != nil {
		var dbErr *pgconn.PgError
		if errors.As(err, &dbErr) && dbErr.Code == "23505" {
			return State{}, &legacyDecision{Outcome: legacyReviewRequired, Evidence: ev}
		}
		return State{}, err
	}
	if err := dismissReviews(ctx, tx, stackID); err != nil {
		return State{}, err
	}
	eventID, err := a.appendAudit(ctx, tx, adoptedEvent(orgID, stackID, "", "system",
		map[string]string{"candidate_id": candidateID(c), "mode": "automatic"}))
	if err != nil {
		return State{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return State{}, err
	}
	audit.Deliver(ctx, eventID, orgID)
	if initialize {
		return State{}, ErrExists
	}
	return state, nil
}

func startManaged(ctx context.Context, tx pgx.Tx, orgID, stackID string, ev legacyEvidence, initial json.RawMessage) (State, error) {
	if err := initializeManagedState(ctx, tx, orgID, stackID, ev.Project, ev.Name, initial); err != nil {
		return State{}, err
	}
	if err := dismissReviews(ctx, tx, stackID); err != nil {
		return State{}, err
	}
	if ev.StartEmptyAt != nil {
		if _, err := tx.Exec(ctx, `UPDATE stacks SET pulumi_start_empty_at = NULL, pulumi_start_empty_request_id = NULL WHERE id = $1`, stackID); err != nil {
			return State{}, err
		}
	}
	return State{Project: ev.Project, Name: ev.Name}, tx.Commit(ctx)
}

var ErrDifferentStackIdentity = errors.New("managed Pulumi state belongs to a different project or stack name; restore its original identity")

func loadStateForAdoption(ctx context.Context, tx pgx.Tx, stackID string) (State, error) {
	var state State
	err := tx.QueryRow(ctx, `
		SELECT project, name, revision, resource_count, pending_ops, invalid_checkpoint_at
		FROM pulumi_states WHERE stack_id = $1 FOR UPDATE
	`, stackID).Scan(&state.Project, &state.Name, &state.Revision, &state.ResourceCount, &state.PendingOps, &state.InvalidCheckpointAt)
	return state, err
}

func saveLegacyAdoption(ctx context.Context, tx pgx.Tx, orgID, stackID, project, name string, c legacyCandidate) (State, error) {
	data, err := compressDeployment(c.deployment)
	if err != nil {
		return State{}, err
	}
	state := State{Project: project, Name: name, ResourceCount: c.resources, PendingOps: c.pending}
	err = tx.QueryRow(ctx, `
		INSERT INTO pulumi_states (stack_id, former_stack_id, org_id, project, name, deployment, revision,
		                          resource_count, pending_ops, source, adopted_from, adopted_at)
		VALUES ($1, $1, $2, $3, $4, $5, 1, $6, $7, 'adopted', $8, now())
		ON CONFLICT (stack_id) DO UPDATE SET project = EXCLUDED.project, name = EXCLUDED.name,
			deployment = EXCLUDED.deployment, revision = pulumi_states.revision + 1,
			resource_count = EXCLUDED.resource_count, pending_ops = EXCLUDED.pending_ops,
			source = 'adopted', adopted_from = EXCLUDED.adopted_from, adopted_at = now(), updated_at = now()
		WHERE pulumi_states.revision = 0 AND pulumi_states.org_id = EXCLUDED.org_id
		RETURNING revision
	`, stackID, orgID, project, name, data, c.resources, c.pending, c.Key).Scan(&state.Revision)
	return state, err
}

func initializeManagedState(ctx context.Context, tx pgx.Tx, orgID, stackID, project, name string, initial json.RawMessage) error {
	var data []byte
	if len(initial) != 0 {
		var err error
		data, err = compressDeployment(initial)
		if err != nil {
			return err
		}
	}
	tag, err := tx.Exec(ctx, `
		INSERT INTO pulumi_states (stack_id, former_stack_id, org_id, project, name, deployment)
		VALUES ($1, $1, $2, $3, $4, $5)
		ON CONFLICT (stack_id) DO UPDATE SET project = EXCLUDED.project, name = EXCLUDED.name,
			deployment = EXCLUDED.deployment, updated_at = now()
		WHERE pulumi_states.revision = 0 AND pulumi_states.org_id = EXCLUDED.org_id
	`, stackID, orgID, project, name, data)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrExists
	}
	return nil
}
