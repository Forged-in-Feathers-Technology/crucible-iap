// SPDX-License-Identifier: AGPL-3.0-or-later

package pulumistate

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/ponack/crucible-iap/internal/testutil"
)

// operate pairs the protocol fixture, which raises reviews, with the operator routes.
type operate struct {
	adoption
	control
}

func newOperate(t *testing.T) operate {
	t.Helper()
	a := newAdoption(t)
	k := control{fixture: a.fixture, h: NewControlHandler(a.pool, a.adopter), org: a.org(t)}
	k.user = k.member(t, "admin")
	return operate{a, k}
}

func (o operate) instanceAdmin(t *testing.T) string {
	t.Helper()
	user := o.control.member(t, "member")
	o.control.exec(t, `UPDATE users SET is_instance_admin = true WHERE id = $1`, user)
	return user
}

func (o operate) post(route, user, body string) *httptest.ResponseRecorder {
	return o.control.call(http.MethodPost, route, user, "", body)
}

func (o operate) count(t *testing.T, action string) (n int) {
	t.Helper()
	if err := o.control.pool.QueryRow(context.Background(), `SELECT count(*) FROM audit_events
		WHERE action = $1 AND resource_id = $2 AND context::text NOT LIKE '%.pulumi/%'`,
		action, o.control.job.StackID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestPulumiOperator_AdoptionIsInstanceAdminOnly(t *testing.T) {
	o := newOperate(t)
	o.name = "custom-" + uuid.NewString()
	o.adoption.path = RoutePrefix + "/api/stacks/crucible/project/" + o.name
	o.put(o.name)
	review := o.block(t)
	instance := o.instanceAdmin(t)
	body := fmt.Sprintf(`{"request_id":%q,"candidate_id":%q}`, review.ID, review.Candidates[0].ID)

	if s, raw := o.control.status(t, o.user, ""); s.Decision == nil || s.Decision.ID != review.ID ||
		s.Capabilities.Adopt || strings.Contains(raw, review.Candidates[0].ID) {
		t.Fatalf("org admin status: %s", raw)
	}
	if s, raw := o.control.status(t, o.control.member(t, "member"), ""); s.Decision != nil || s.Capabilities.Transfer {
		t.Fatalf("member status: %s", raw)
	}
	for name, res := range map[string]*httptest.ResponseRecorder{
		"org admin read":    o.control.call(http.MethodGet, "/adoption", o.user, "", ""),
		"org admin confirm": o.post("/adoption/confirm", o.user, body),
		"sa admin confirm":  o.control.call(http.MethodPost, "/adoption/confirm", "sa:x", "admin", body),
	} {
		if res.Code != http.StatusForbidden {
			t.Errorf("%s: %d", name, res.Code)
		}
	}
	read := o.control.call(http.MethodGet, "/adoption", instance, "", "")
	if read.Code != http.StatusOK || strings.Contains(read.Body.String(), ".pulumi/") || strings.Contains(read.Body.String(), "urn:") {
		t.Fatalf("read %d %s", read.Code, read.Body)
	}
	if res := o.post("/adoption/confirm", instance, body); res.Code != http.StatusNoContent {
		t.Fatalf("confirm %d %s", res.Code, res.Body)
	}
	if source, _ := o.stored(t); source != "adopted" {
		t.Fatal("not adopted")
	}
}

func (o operate) missingState(t *testing.T) (AdoptionReview, string) {
	t.Helper()
	o.priorRun(t, time.Now().Add(-time.Hour))
	review := o.block(t)
	return review, fmt.Sprintf(`{"request_id":%q,"confirm":true}`, review.ID)
}

// nextRun switches the protocol token to a fresh run, as a retry would.
func (o *operate) nextRun(t *testing.T) {
	t.Helper()
	o.adoption.job.RunID = testutil.InsertRun(t, o.control.pool, o.control.job.StackID, "planning", "tracked")
	dispatched(t, o.control.pool, o.adoption.job.RunID)
}

func TestPulumiOperator_StartEmpty(t *testing.T) {
	o := newOperate(t)
	review, body := o.missingState(t)
	if res := o.post("/start-empty", o.control.member(t, "member"), body); res.Code != http.StatusForbidden {
		t.Fatalf("member: %d", res.Code)
	}
	for _, bad := range []string{`{}`, `{"request_id":"` + review.ID + `"}`} {
		if res := o.post("/start-empty", o.user, bad); res.Code != http.StatusBadRequest {
			t.Fatalf("%s: %d", bad, res.Code)
		}
	}
	fabricated := `{"request_id":"` + uuid.NewString() + `","confirm":true}`
	if res := o.post("/start-empty", o.user, fabricated); res.Code != http.StatusNotFound {
		t.Fatalf("fabricated: %d", res.Code)
	}
	if res := o.post("/start-empty", o.user, body); res.Code != http.StatusNoContent {
		t.Fatalf("approve: %d %s", res.Code, res.Body)
	}
	if res := o.post("/start-empty", o.user, body); res.Code != http.StatusConflict {
		t.Fatalf("reuse: %d", res.Code)
	}
	if o.count(t, "pulumi.state.start_empty_approved") != 1 {
		t.Fatal("audit")
	}
	o.nextRun(t)
	if get, init := o.adoption.get(t), o.adoption.init(t); get != http.StatusNotFound || init != http.StatusOK {
		t.Fatalf("after approval: get %d init %d", get, init)
	}
	var left int
	if err := o.control.pool.QueryRow(context.Background(), `SELECT count(*) FROM stacks WHERE id = $1
		AND (pulumi_start_empty_at IS NOT NULL OR pulumi_start_empty_request_id IS NOT NULL)`,
		o.control.job.StackID).Scan(&left); err != nil || left != 0 {
		t.Fatalf("approval not consumed: %d %v", left, err)
	}
}

func TestPulumiOperator_StartEmptyEvidenceExpires(t *testing.T) {
	for name, change := range map[string]func(*testing.T, operate){
		"new history":    func(t *testing.T, o operate) { o.priorRun(t, time.Now()) },
		"object appears": func(_ *testing.T, o operate) { o.put(o.name) },
	} {
		t.Run(name+" before approval", func(t *testing.T) {
			o := newOperate(t)
			_, body := o.missingState(t)
			change(t, o)
			if res := o.post("/start-empty", o.user, body); res.Code != http.StatusConflict {
				t.Fatalf("%d", res.Code)
			}
		})
		t.Run(name+" after approval", func(t *testing.T) {
			o := newOperate(t)
			o.reader.at = time.Now().Add(-48 * time.Hour)
			_, body := o.missingState(t)
			if res := o.post("/start-empty", o.user, body); res.Code != http.StatusNoContent {
				t.Fatal(res.Code)
			}
			change(t, o)
			o.nextRun(t)
			if code := o.adoption.init(t); code != http.StatusConflict {
				t.Fatalf("init: %d", code)
			}
			if source, _ := o.stored(t); source != "" {
				t.Fatalf("state written: %s", source)
			}
		})
	}
}

func (o operate) propose(t *testing.T, mode string, epoch, revision int64) string {
	t.Helper()
	var id string
	var fingerprint *string
	if mode == "external" {
		f := "sha256-of-url"
		fingerprint = &f
	}
	if err := o.control.pool.QueryRow(context.Background(), `
		INSERT INTO pulumi_backend_switch_requests (stack_id, requested_by_run_id, target_mode, target_fingerprint,
			source_epoch, expected_revision) VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (stack_id) DO UPDATE SET id = gen_random_uuid(), target_mode = EXCLUDED.target_mode,
			target_fingerprint = EXCLUDED.target_fingerprint, source_epoch = EXCLUDED.source_epoch,
			expected_revision = EXCLUDED.expected_revision
		RETURNING id`, o.control.job.StackID, o.control.job.RunID, mode, fingerprint, epoch, revision).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func transition(id, action string) string {
	return fmt.Sprintf(`{"request_id":%q,"action":%q}`, id, action)
}

func TestPulumiOperator_BackendTransition(t *testing.T) {
	o := newOperate(t)
	id := o.propose(t, "external", 0, -1)
	s, raw := o.control.status(t, o.user, "")
	if s.BackendSwitch == nil || s.BackendSwitch.Action != actionUseExternal || strings.Contains(raw, "sha256-of-url") {
		t.Fatalf("status %s", raw)
	}
	if res := o.post("/backend-transition", o.control.member(t, "member"), transition(id, actionUseExternal)); res.Code != http.StatusForbidden {
		t.Fatalf("member: %d", res.Code)
	}
	for name, body := range map[string]string{
		"wrong action": transition(id, actionUseExisting),
		"unknown id":   transition(uuid.NewString(), actionUseExternal),
	} {
		if res := o.post("/backend-transition", o.user, body); res.Code < 400 {
			t.Errorf("%s: %d", name, res.Code)
		}
	}
	for range 2 {
		if res := o.post("/backend-transition", o.user, transition(id, actionUseExternal)); res.Code != http.StatusNoContent {
			t.Fatalf("approve: %d %s", res.Code, res.Body)
		}
	}
	if o.count(t, "pulumi.backend.switch_approved") != 1 {
		t.Fatal("repeat approval audited twice or not at all")
	}
	// One proposal per stack, so make and check each in turn.
	for _, stale := range []struct{ epoch, revision int64 }{{7, -1}, {0, 3}} {
		id := o.propose(t, "external", stale.epoch, stale.revision)
		if res := o.post("/backend-transition", o.user, transition(id, actionUseExternal)); res.Code != http.StatusConflict {
			t.Errorf("stale %+v: %d", stale, res.Code)
		}
	}
}

func TestPulumiOperator_ReturnToRetainedState(t *testing.T) {
	o := newOperate(t)
	o.control.exec(t, `INSERT INTO pulumi_states (stack_id, former_stack_id, org_id, project, name, revision)
		SELECT id, id, org_id, 'project', 'n', 4 FROM stacks WHERE id = $1`, o.control.job.StackID)
	id := o.propose(t, "managed", 0, 4)
	if res := o.post("/backend-transition", o.user, transition(id, actionUseManaged)); res.Code != http.StatusConflict {
		t.Fatalf("without use_existing: %d", res.Code)
	}
	if res := o.post("/backend-transition", o.user, transition(id, actionUseExisting)); res.Code != http.StatusNoContent {
		t.Fatalf("%d %s", res.Code, res.Body)
	}
}

func TestPulumiOperator_UnresolvedExternalApplyFences(t *testing.T) {
	o := newOperate(t)
	id := o.propose(t, "external", 0, -1)
	run := testutil.InsertRun(t, o.control.pool, o.control.job.StackID, "canceled", "tracked")
	o.control.exec(t, `UPDATE runs SET pulumi_dispatch_mode = 'external',
		pulumi_dispatch_expires_at = now() + interval '1 hour' WHERE id = $1`, run)
	stopped := `{"run_id":"` + run + `","confirm_stopped":true}`

	refused := func(name string, res *httptest.ResponseRecorder) {
		t.Helper()
		if res.Code != http.StatusConflict {
			t.Errorf("%s: %d %s", name, res.Code, res.Body)
		}
	}
	refused("switch", o.post("/backend-transition", o.user, transition(id, actionUseExternal)))
	refused("upload", o.control.upload(o.user, exported))
	refused("early confirm", o.post("/confirm-stopped", o.user, stopped))
	if s, raw := o.control.status(t, o.user, ""); s.UnconfirmedDispatch == nil || s.UnconfirmedDispatch.Confirmable {
		t.Fatalf("status %s", raw)
	}
	o.control.exec(t, `UPDATE runs SET pulumi_dispatch_expires_at = now() - interval '1 minute' WHERE id = $1`, run)
	refused("expiry alone", o.post("/backend-transition", o.user, transition(id, actionUseExternal)))
	if res := o.post("/confirm-stopped", o.control.member(t, "member"), stopped); res.Code != http.StatusForbidden {
		t.Fatalf("member: %d", res.Code)
	}
	if res := o.post("/confirm-stopped", o.user, stopped); res.Code != http.StatusNoContent {
		t.Fatalf("confirm: %d %s", res.Code, res.Body)
	}
	refused("repeat", o.post("/confirm-stopped", o.user, stopped))
	if res := o.post("/backend-transition", o.user, transition(id, actionUseExternal)); res.Code != http.StatusNoContent {
		t.Fatalf("after confirm: %d %s", res.Code, res.Body)
	}
	var out map[string]any
	res := o.control.call(http.MethodGet, "", o.user, "", "")
	if json.Unmarshal(res.Body.Bytes(), &out) != nil || out["unconfirmed_dispatch"] != nil || o.count(t, "pulumi.dispatch.stop_confirmed") != 1 {
		t.Fatalf("after: %s", res.Body)
	}
}
