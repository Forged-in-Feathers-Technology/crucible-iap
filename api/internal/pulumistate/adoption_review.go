// SPDX-License-Identifier: AGPL-3.0-or-later

package pulumistate

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/ponack/crucible-iap/internal/audit"
)

var (
	// ErrReviewNotFound covers unknown IDs and IDs of another org or stack.
	ErrReviewNotFound = errors.New("legacy Pulumi review not found")
	// ErrReviewStale means the reviewed facts no longer hold; a new run is needed.
	ErrReviewStale = errors.New("legacy Pulumi state changed since review; start a new run and review again")
)

// AdoptionReview is the operator-safe view of a blocked stack. It carries no
// object key, checksum or state content.
type AdoptionReview struct {
	ID         string            `json:"id"`
	Outcome    string            `json:"outcome"`
	Project    string            `json:"project"`
	Name       string            `json:"name"`
	Reason     string            `json:"reason"`
	CreatedAt  time.Time         `json:"created_at"`
	Candidates []ReviewCandidate `json:"candidates,omitempty"`
}

// ReviewCandidate summarizes one checkpoint an instance admin may choose.
type ReviewCandidate struct {
	ID           string    `json:"id"`
	Scoped       bool      `json:"scoped"`
	LastModified time.Time `json:"last_modified"`
}

// reviewEvidence is everything a decision rested on. Confirmation rebuilds it
// and requires an exact match.
type reviewEvidence struct {
	Project            string
	Name               string
	Revision           *int64
	HistoryAt          *time.Time
	MutationAt         *time.Time
	StartEmptyAt       *time.Time
	ExternalAt         *time.Time
	BackendConfirmedAt *time.Time
	ExternalConfigured bool
	CustomConfigured   bool
	Candidates         []evidenceCandidate
}

type evidenceCandidate struct {
	ID           string
	Key          string
	Scoped       bool
	Disposition  string
	SHA256       string     `json:",omitempty"`
	LastModified *time.Time `json:",omitempty"`
	VersionID    string     `json:",omitempty"`
	ETag         string     `json:",omitempty"`
}

func candidateID(c legacyCandidate) string {
	sum := sha256.Sum256([]byte(c.Key + "\x00" + c.SHA256 + "\x00" + c.VersionID + "\x00" + c.ETag))
	return hex.EncodeToString(sum[:16])
}

// utc normalizes to the precision and zone that survive a database round trip.
func utc(t *time.Time) *time.Time {
	if t == nil || t.IsZero() {
		return nil
	}
	v := t.UTC().Truncate(time.Microsecond)
	return &v
}

// snapshot reduces evidence to what may be stored. Blocked-by-failure outcomes
// keep only the shape of the lookup.
func snapshot(ev legacyEvidence, outcome legacyOutcome) reviewEvidence {
	out := reviewEvidence{
		Project: ev.Project, Name: ev.Name, Revision: ev.ExpectedRevision,
		HistoryAt: utc(ev.HistoryAt), MutationAt: utc(ev.MutationAt), StartEmptyAt: utc(ev.StartEmptyAt),
		ExternalAt: utc(ev.ExternalAt), BackendConfirmedAt: utc(ev.BackendConfirmedAt),
		ExternalConfigured: ev.ExternalConfigured, CustomConfigured: ev.CustomConfigured,
	}
	shapeOnly := outcome == legacyCorrupt || outcome == legacyUnavailable
	for _, c := range ev.Candidates {
		e := evidenceCandidate{Key: c.Key, Scoped: c.Scoped, Disposition: c.Disposition}
		if !shapeOnly && c.Disposition == "eligible" {
			e.ID, e.SHA256, e.VersionID, e.ETag = candidateID(c), c.SHA256, c.VersionID, c.ETag
			e.LastModified = utc(&c.LastModified)
		}
		out.Candidates = append(out.Candidates, e)
	}
	return out
}

func (e reviewEvidence) eligible() []evidenceCandidate {
	var out []evidenceCandidate
	for _, c := range e.Candidates {
		if c.Disposition == "eligible" {
			out = append(out, c)
		}
	}
	return out
}

func (e reviewEvidence) equal(other reviewEvidence) bool {
	a, errA := json.Marshal(e)
	b, errB := json.Marshal(other)
	return errA == nil && errB == nil && string(a) == string(b)
}

// recordReview stores the decision for the operator under the caller's stack
// lock. An identical pending review keeps its ID; anything else supersedes it.
func recordReview(ctx context.Context, tx pgx.Tx, orgID string, job *jobIdentity, d *legacyDecision) error {
	if job.RunID != "" {
		if _, err := tx.Exec(ctx, `UPDATE runs SET pulumi_blocked_at = now() WHERE id = $1 AND stack_id = $2`,
			job.RunID, job.StackID); err != nil {
			return err
		}
	}
	ev := snapshot(d.Evidence, d.Outcome)
	pending, err := loadReview(ctx, tx, orgID, job.StackID, "")
	if err != nil && !errors.Is(err, ErrReviewNotFound) {
		return err
	}
	if err == nil && pending.outcome == d.Outcome && pending.evidence.equal(ev) {
		return nil
	}
	if err := dismissReviews(ctx, tx, job.StackID); err != nil {
		return err
	}
	var key *string
	if found := ev.eligible(); d.Outcome == legacyReviewRequired && len(found) == 1 {
		key = &found[0].Key
	}
	raw, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO pulumi_adoption_requests (stack_id, org_id, project, name, legacy_key, reason, outcome,
			candidate_evidence, expected_revision, expected_history_at, expected_start_empty_at,
			expected_external_backend_at, expected_backend_confirmed_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
	`, job.StackID, orgID, ev.Project, ev.Name, key, d.Error(), string(d.Outcome), raw, ev.Revision,
		ev.HistoryAt, ev.StartEmptyAt, ev.ExternalAt, ev.BackendConfirmedAt)
	return err
}

func dismissReviews(ctx context.Context, tx pgx.Tx, stackID string) error {
	_, err := tx.Exec(ctx, `
		UPDATE pulumi_adoption_requests SET resolved_at = now(), resolution = 'dismissed'
		WHERE stack_id = $1 AND resolved_at IS NULL
	`, stackID)
	return err
}

type storedReview struct {
	AdoptionReview
	outcome    legacyOutcome
	evidence   reviewEvidence
	resolution string
	chosen     string
}

type queryRower interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

// loadReview reads one review scoped to org and stack. An empty requestID
// selects the pending one.
func loadReview(ctx context.Context, q queryRower, orgID, stackID, requestID string) (storedReview, error) {
	var r storedReview
	var raw []byte
	err := q.QueryRow(ctx, `
		SELECT id, outcome, project, name, reason, created_at, candidate_evidence,
		       COALESCE(resolution, ''), COALESCE(resolved_candidate, '')
		FROM pulumi_adoption_requests
		WHERE org_id = $1 AND stack_id = $2
		  AND CASE WHEN $3 = '' THEN resolved_at IS NULL ELSE id::text = $3 END
	`, orgID, stackID, requestID).Scan(&r.ID, &r.outcome, &r.Project, &r.Name, &r.Reason,
		&r.CreatedAt, &raw, &r.resolution, &r.chosen)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, ErrReviewNotFound
	}
	if err != nil {
		return r, err
	}
	r.Outcome = string(r.outcome)
	return r, json.Unmarshal(raw, &r.evidence)
}

// Pending returns the stack's open review, or nil when there is none.
func (a *LegacyAdopter) Pending(ctx context.Context, orgID, stackID string) (*AdoptionReview, error) {
	r, err := loadReview(ctx, a.pool, orgID, stackID, "")
	if errors.Is(err, ErrReviewNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if r.outcome == legacyReviewRequired {
		for _, c := range r.evidence.eligible() {
			r.Candidates = append(r.Candidates,
				ReviewCandidate{ID: c.ID, Scoped: c.Scoped, LastModified: *c.LastModified})
		}
	}
	return &r.AdoptionReview, nil
}

// reexamine repeats the lookup for a stored review. The caller holds the stack
// lock. It returns the current candidates only if nothing differs.
func (a *LegacyAdopter) reexamine(ctx context.Context, tx pgx.Tx, orgID, stackID string, r storedReview, retainKey string) ([]legacyCandidate, error) {
	ev, err := loadLegacyEvidence(ctx, tx, orgID, stackID, "", r.Project, r.Name)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrReviewNotFound
	}
	if err != nil {
		return nil, err
	}
	state, err := loadStateForAdoption(ctx, tx, stackID)
	switch {
	case err == nil && state.Revision > 0:
		return nil, ErrReviewStale
	case err == nil:
		ev.ExpectedRevision = &state.Revision
	case !errors.Is(err, ErrNotFound):
		return nil, err
	}
	ev.Candidates, err = a.examine(ctx, r.Project, r.Name, retainKey)
	if err != nil {
		return nil, err
	}
	if !snapshot(ev, r.outcome).equal(r.evidence) {
		return nil, ErrReviewStale
	}
	return ev.Candidates, nil
}

// RecheckMissingDecision verifies that a missing-history review still describes
// the stack. The caller holds the stack lock in tx.
func (a *LegacyAdopter) RecheckMissingDecision(ctx context.Context, tx pgx.Tx, orgID, stackID, requestID string) error {
	r, err := loadReview(ctx, tx, orgID, stackID, requestID)
	if err != nil {
		return err
	}
	if r.resolution != "" || r.outcome != legacyMissingHistory {
		return ErrReviewStale
	}
	found, err := a.reexamine(ctx, tx, orgID, stackID, r, "")
	if err != nil {
		return err
	}
	for _, c := range found {
		if c.Disposition != "absent" {
			return ErrReviewStale
		}
	}
	return nil
}

// Confirm adopts the reviewed candidate. The caller must already have
// authorized actorID as an instance admin.
func (a *LegacyAdopter) Confirm(ctx context.Context, orgID, stackID, requestID, candidateID, actorID string) error {
	if requestID == "" || candidateID == "" || actorID == "" {
		return ErrReviewNotFound
	}
	tx, err := a.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var locked string
	err = tx.QueryRow(ctx, `SELECT id FROM stacks WHERE id = $1 AND org_id = $2 AND tool = 'pulumi' FOR UPDATE`,
		stackID, orgID).Scan(&locked)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrReviewNotFound
	}
	if err != nil {
		return err
	}
	r, err := loadReview(ctx, tx, orgID, stackID, requestID)
	if err != nil {
		return err
	}
	if r.resolution == "adopted" && r.chosen == candidateID {
		return nil
	}
	chosen, err := a.verifyChoice(ctx, tx, orgID, stackID, r, candidateID)
	if err != nil {
		return err
	}
	eventID, err := a.commitChoice(ctx, tx, orgID, stackID, r, chosen, actorID)
	if err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	audit.Deliver(ctx, eventID, orgID)
	return nil
}

// verifyChoice returns the chosen candidate, re-read and unchanged, with no
// competing writer or claim.
func (a *LegacyAdopter) verifyChoice(ctx context.Context, tx pgx.Tx, orgID, stackID string, r storedReview, id string) (legacyCandidate, error) {
	var none legacyCandidate
	if r.resolution != "" || r.outcome != legacyReviewRequired {
		return none, ErrReviewStale
	}
	var key string
	for _, c := range r.evidence.eligible() {
		if c.ID == id {
			key = c.Key
		}
	}
	if key == "" {
		return none, ErrReviewNotFound
	}
	found, err := a.reexamine(ctx, tx, orgID, stackID, r, key)
	if err != nil {
		return none, err
	}
	var busy bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM pulumi_updates WHERE stack_id = $1 AND NOT dry_run
		  AND completed_at IS NULL AND lease_expires_at > clock_timestamp())
	`, stackID).Scan(&busy); err != nil {
		return none, err
	}
	claimed, err := legacyClaimed(ctx, tx, stackID, key)
	if err != nil {
		return none, err
	}
	for _, c := range found {
		if c.Key == key && !busy && !claimed {
			return c, nil
		}
	}
	return none, ErrReviewStale
}

func (a *LegacyAdopter) commitChoice(ctx context.Context, tx pgx.Tx, orgID, stackID string, r storedReview, c legacyCandidate, actorID string) (int64, error) {
	if _, err := saveLegacyAdoption(ctx, tx, orgID, stackID, r.Project, r.Name, c); err != nil {
		var dbErr *pgconn.PgError
		if errors.Is(err, pgx.ErrNoRows) || (errors.As(err, &dbErr) && dbErr.Code == "23505") {
			return 0, ErrReviewStale
		}
		return 0, err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE pulumi_adoption_requests
		SET resolved_at = now(), resolved_by = $2, resolution = 'adopted', resolved_candidate = $3
		WHERE id = $1
	`, r.ID, actorID, candidateID(c)); err != nil {
		return 0, err
	}
	return a.appendAudit(ctx, tx, adoptedEvent(orgID, stackID, actorID, "user",
		map[string]string{"request_id": r.ID, "candidate_id": candidateID(c), "mode": "confirmed"}))
}

func adoptedEvent(orgID, stackID, actorID, actorType string, detail map[string]string) audit.Event {
	raw, _ := json.Marshal(detail) // a string map always marshals
	return audit.Event{
		ActorID: actorID, ActorType: actorType, Action: "pulumi.state.adopted",
		ResourceID: stackID, ResourceType: "stack", OrgID: orgID, Context: raw,
	}
}

// legacyClaimed reports whether another stack, live or retired, already
// consumed this object.
func legacyClaimed(ctx context.Context, tx pgx.Tx, stackID, key string) (bool, error) {
	var claimed bool
	err := tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM pulumi_states WHERE adopted_from = $1 AND former_stack_id <> $2)
	`, key, stackID).Scan(&claimed)
	return claimed, err
}
