// SPDX-License-Identifier: AGPL-3.0-or-later

package pulumistate

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/ponack/crucible-iap/internal/audit"
	"github.com/ponack/crucible-iap/internal/testutil"
)

// block runs a first select, then ends the run the way the worker would, so
// later checks see it as history unless the guard excluded it.
func (a adoption) block(t *testing.T) AdoptionReview {
	t.Helper()
	if code := a.get(t); code != http.StatusConflict && code != http.StatusServiceUnavailable {
		t.Fatalf("want refusal, got %d", code)
	}
	a.exec(t, `UPDATE runs SET status = 'failed', started_at = now(), finished_at = now() WHERE id = $1`, a.job.RunID)
	r, err := a.adopter.Pending(context.Background(), a.org(t), a.job.StackID)
	if err != nil || r == nil {
		t.Fatalf("pending review: %v %v", r, err)
	}
	return *r
}

func (a adoption) org(t *testing.T) string {
	t.Helper()
	var org string
	if err := a.pool.QueryRow(context.Background(), `SELECT org_id FROM stacks WHERE id = $1`, a.job.StackID).Scan(&org); err != nil {
		t.Fatal(err)
	}
	return org
}

// custom renames the fixture to a unique non-default name with one checkpoint.
func custom(t *testing.T) adoption {
	t.Helper()
	a := newAdoption(t)
	a.name = "custom-" + uuid.NewString()
	a.path = RoutePrefix + "/api/stacks/crucible/project/" + a.name
	a.put(a.name)
	return a
}

func (a adoption) confirm(t *testing.T, request, candidate, actor string) error {
	t.Helper()
	return a.adopter.Confirm(context.Background(), a.org(t), a.job.StackID, request, candidate, actor)
}

func (a adoption) audits(t *testing.T, actorType string) int {
	t.Helper()
	var n int
	if err := a.pool.QueryRow(context.Background(), `
		SELECT count(*) FROM audit_events
		WHERE action = 'pulumi.state.adopted' AND resource_id = $1 AND actor_type = $2
		  AND context::text NOT LIKE '%.pulumi/%' AND context::text NOT LIKE '%urn:%'
	`, a.job.StackID, actorType).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (a adoption) untouched(t *testing.T) {
	t.Helper()
	if source, _ := a.stored(t); source != "" {
		t.Fatalf("state written: %s", source)
	}
	if n := a.audits(t, "user"); n != 0 {
		t.Fatalf("audit rows: %d", n)
	}
}

func TestAdoptionReview_ConfirmCustomName(t *testing.T) {
	a := custom(t)
	user := testutil.InsertUser(t, a.pool)
	r := a.block(t)
	if r.Outcome != "review_required" || len(r.Candidates) != 1 || r.Name != a.name ||
		strings.Contains(r.Reason, ".pulumi") {
		t.Fatalf("review %+v", r)
	}
	var evidence string
	if err := a.pool.QueryRow(context.Background(),
		`SELECT candidate_evidence::text FROM pulumi_adoption_requests WHERE id = $1`, r.ID).Scan(&evidence); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(evidence, "urn:") || strings.Contains(evidence, "salt") {
		t.Fatalf("evidence holds state: %s", evidence)
	}
	for range 2 {
		if err := a.confirm(t, r.ID, r.Candidates[0].ID, user); err != nil {
			t.Fatal(err)
		}
	}
	if source, revision := a.stored(t); source != "adopted" || revision != 1 {
		t.Fatalf("stored %q revision %d", source, revision)
	}
	if n := a.audits(t, "user"); n != 1 {
		t.Fatalf("audit rows: %d", n)
	}
	if code := a.get(t); code != http.StatusOK {
		t.Fatalf("get after confirm: %d", code)
	}
}

func TestAdoptionReview_ConfirmStaleDefault(t *testing.T) {
	a := newAdoption(t)
	a.put(a.name)
	a.reader.at = time.Now().Add(-48 * time.Hour)
	a.priorRun(t, time.Now().Add(-time.Hour))
	r := a.block(t)
	if err := a.confirm(t, r.ID, r.Candidates[0].ID, testutil.InsertUser(t, a.pool)); err != nil {
		t.Fatal(err)
	}
}

func TestAdoptionReview_ChooseFromAmbiguous(t *testing.T) {
	a := newAdoption(t)
	a.put(a.name)
	other := `{"resources":[]}`
	a.reader.objects[".pulumi/stacks/"+a.name+".json"] = legacyFile(a.name, other)
	r := a.block(t)
	if len(r.Candidates) != 2 {
		t.Fatalf("candidates %+v", r.Candidates)
	}
	id := r.Candidates[0].ID
	if r.Candidates[0].Scoped {
		id = r.Candidates[1].ID
	}
	if err := a.confirm(t, r.ID, id, testutil.InsertUser(t, a.pool)); err != nil {
		t.Fatal(err)
	}
	got, err := Store{pool: a.pool}.Export(context.Background(), a.job.StackID)
	if err != nil || string(got) != other {
		t.Fatalf("export %s %v", got, err)
	}
}

func TestAdoptionReview_UnknownIDsAndOtherOrg(t *testing.T) {
	a, b := custom(t), custom(t)
	user := testutil.InsertUser(t, a.pool)
	r := a.block(t)
	id := r.Candidates[0].ID
	for name, err := range map[string]error{
		"request":   a.confirm(t, uuid.NewString(), id, user),
		"malformed": a.confirm(t, "nope", id, user),
		"candidate": a.confirm(t, r.ID, "nope", user),
		"org":       a.adopter.Confirm(context.Background(), b.org(t), a.job.StackID, r.ID, id, user),
		"stack":     b.confirm(t, r.ID, id, user),
	} {
		if !errors.Is(err, ErrReviewNotFound) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if got, err := a.adopter.Pending(context.Background(), b.org(t), a.job.StackID); got != nil || err != nil {
		t.Fatalf("cross-org pending: %v %v", got, err)
	}
	a.untouched(t)
}

func TestAdoptionReview_ChangedEvidence(t *testing.T) {
	for name, change := range map[string]func(*testing.T, adoption){
		"bytes": func(_ *testing.T, a adoption) {
			a.reader.objects[a.key(a.name)] = legacyFile(a.name, `{"resources":[]}`)
		},
		"gone": func(_ *testing.T, a adoption) { delete(a.reader.objects, a.key(a.name)) },
		"corrupt": func(_ *testing.T, a adoption) {
			a.reader.objects[a.key(a.name)] = []byte(`{`)
		},
		"unreadable": func(_ *testing.T, a adoption) { a.reader.err = errors.New("denied") },
		"backend marker": func(t *testing.T, a adoption) {
			a.exec(t, `UPDATE stacks SET pulumi_external_backend_at = now() WHERE id = $1`, a.job.StackID)
		},
		"new history": func(t *testing.T, a adoption) { a.priorRun(t, time.Now()) },
		"competing state": func(t *testing.T, a adoption) {
			a.exec(t, `INSERT INTO pulumi_states (stack_id, former_stack_id, org_id, project, name, revision)
				SELECT id, id, org_id, 'project', 'other', 1 FROM stacks WHERE id = $1`, a.job.StackID)
		},
	} {
		t.Run(name, func(t *testing.T) {
			a := custom(t)
			a.reader.at = time.Now().Add(-time.Minute)
			r := a.block(t)
			change(t, a)
			err := a.confirm(t, r.ID, r.Candidates[0].ID, testutil.InsertUser(t, a.pool))
			if !errors.Is(err, ErrReviewStale) {
				t.Fatalf("got %v", err)
			}
			if a.audits(t, "user") != 0 {
				t.Fatal("audited")
			}
		})
	}
}

func TestAdoptionReview_Superseded(t *testing.T) {
	a := custom(t)
	a.reader.at = time.Now().Add(-time.Minute)
	first := a.block(t)
	if again := a.block(t); again.ID != first.ID {
		t.Fatal("identical evidence replaced the review")
	}
	a.reader.objects[a.key(a.name)] = legacyFile(a.name, `{"resources":[]}`)
	second := a.block(t)
	if second.ID == first.ID {
		t.Fatal("changed evidence kept the review")
	}
	err := a.confirm(t, first.ID, first.Candidates[0].ID, testutil.InsertUser(t, a.pool))
	if !errors.Is(err, ErrReviewStale) {
		t.Fatalf("got %v", err)
	}
	a.untouched(t)
}

func TestAdoptionReview_ConcurrentSameObject(t *testing.T) {
	a, b := custom(t), custom(t)
	b.name, b.path = a.name, a.path
	b.reader.objects, b.reader.at = a.reader.objects, time.Now().Add(-time.Minute)
	a.reader.at = b.reader.at
	ra, rb := a.block(t), b.block(t)
	user := testutil.InsertUser(t, a.pool)
	orgA, orgB := a.org(t), b.org(t)
	results := make(chan error, 2)
	go func() {
		results <- a.adopter.Confirm(context.Background(), orgA, a.job.StackID, ra.ID, ra.Candidates[0].ID, user)
	}()
	go func() {
		results <- b.adopter.Confirm(context.Background(), orgB, b.job.StackID, rb.ID, rb.Candidates[0].ID, user)
	}()
	first, second := <-results, <-results
	if (first == nil) == (second == nil) {
		t.Fatalf("want exactly one winner: %v / %v", first, second)
	}
	if loser := errors.Join(first, second); !errors.Is(loser, ErrReviewStale) {
		t.Fatalf("loser: %v", loser)
	}
}

func TestAdoptionReview_AuditFailureRollsBack(t *testing.T) {
	a := custom(t)
	r := a.block(t)
	a.adopter.appendAudit = failingAudit
	if err := a.confirm(t, r.ID, r.Candidates[0].ID, testutil.InsertUser(t, a.pool)); err == nil {
		t.Fatal("confirmed without audit")
	}
	a.untouched(t)
	if got, err := a.adopter.Pending(context.Background(), a.org(t), a.job.StackID); err != nil || got == nil || got.ID != r.ID {
		t.Fatalf("review lost: %v %v", got, err)
	}
}

func TestAdoptionReview_AutomaticIsAudited(t *testing.T) {
	a := newAdoption(t)
	a.put(a.name)
	a.adopter.appendAudit = failingAudit
	if code := a.get(t); code != http.StatusInternalServerError {
		t.Fatalf("get without audit: %d", code)
	}
	a.untouched(t)
	a.adopter.appendAudit = NewLegacyAdopter(nil, nil).appendAudit
	if code := a.get(t); code != http.StatusOK || a.audits(t, "system") != 1 {
		t.Fatalf("automatic adoption: %d", code)
	}
}

func (a adoption) recheck(t *testing.T, request string) error {
	t.Helper()
	ctx := context.Background()
	tx, err := a.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockStack(ctx, tx, a.job.StackID); err != nil {
		t.Fatal(err)
	}
	return a.adopter.RecheckMissingDecision(ctx, tx, a.org(t), a.job.StackID, request)
}

func TestAdoptionReview_MissingHistory(t *testing.T) {
	a := newAdoption(t)
	a.priorRun(t, time.Now().Add(-time.Hour))
	r := a.block(t)
	if r.Outcome != "missing_history" || len(r.Candidates) != 0 {
		t.Fatalf("review %+v", r)
	}
	if err := a.recheck(t, r.ID); err != nil {
		t.Fatalf("recheck after the blocked run ended: %v", err)
	}
	if err := a.recheck(t, uuid.NewString()); !errors.Is(err, ErrReviewNotFound) {
		t.Fatalf("fabricated id: %v", err)
	}
	a.put(a.name)
	if err := a.recheck(t, r.ID); !errors.Is(err, ErrReviewStale) {
		t.Fatalf("object appeared: %v", err)
	}
}

func TestAdoptionReview_FailedLookupsAreNotConfirmable(t *testing.T) {
	for outcome, setup := range map[string]func(adoption){
		"corrupt":     func(a adoption) { a.reader.objects[a.key(a.name)] = []byte(`{`) },
		"unavailable": func(a adoption) { a.reader.err = errors.New("secret storage detail") },
	} {
		t.Run(outcome, func(t *testing.T) {
			a := newAdoption(t)
			setup(a)
			r := a.block(t)
			if r.Outcome != outcome || len(r.Candidates) != 0 || strings.Contains(r.Reason, "secret storage") {
				t.Fatalf("review %+v", r)
			}
			var evidence string
			if err := a.pool.QueryRow(context.Background(),
				`SELECT candidate_evidence::text FROM pulumi_adoption_requests WHERE id = $1`, r.ID).Scan(&evidence); err != nil {
				t.Fatal(err)
			}
			if strings.Contains(evidence, "SHA256") || strings.Contains(evidence, "secret storage") {
				t.Fatalf("evidence %s", evidence)
			}
			if err := a.recheck(t, r.ID); !errors.Is(err, ErrReviewStale) {
				t.Fatalf("recheck: %v", err)
			}
		})
	}
}

func failingAudit(context.Context, pgx.Tx, audit.Event) (int64, error) {
	return 0, errors.New("audit unavailable")
}
