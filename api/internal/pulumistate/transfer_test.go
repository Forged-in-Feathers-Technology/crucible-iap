// SPDX-License-Identifier: AGPL-3.0-or-later

package pulumistate

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/labstack/echo/v4"
	"github.com/ponack/crucible-iap/internal/audit"
)

// Odd spacing, key order and a huge number prove the bytes are not re-encoded.
const exported = `{ "secrets_providers": {"type":"passphrase","state":{"salt":"v1:x"}},
   "future":12345678901234567890,
   "resources":[{"urn":"urn:pulumi:stack::project::t::a","outputs":{"pw":{"` + secretSigKey +
	`":"1b47061264138c4ac30d75fd1eb44270","ciphertext":"v1:abc"},"html":"<&>"}}] }`

const uploadURL = "/checkpoint?project=project&name=stack"

// newTransfer is a Pulumi stack with no managed state at all.
func newTransfer(t *testing.T) control {
	t.Helper()
	k := control{fixture: newFixture(t, false)}
	if err := k.pool.QueryRow(context.Background(), `SELECT org_id FROM stacks WHERE id = $1`,
		k.job.StackID).Scan(&k.org); err != nil {
		t.Fatal(err)
	}
	k.h = NewControlHandler(k.pool, NewLegacyAdopter(k.pool, &legacyTestReader{}))
	k.user = k.member(t, "admin")
	return k
}

func export(deployment string) string { return `{"version":3,"deployment":` + deployment + `}` }

func (k control) upload(user, deployment string) *httptest.ResponseRecorder {
	return k.call(http.MethodPut, uploadURL, user, "", export(deployment))
}

func (k control) download(user, saRole string) *httptest.ResponseRecorder {
	return k.call(http.MethodGet, "/checkpoint", user, saRole, "")
}

func (k control) events(t *testing.T, action string) (n int) {
	t.Helper()
	if err := k.pool.QueryRow(context.Background(), `
		SELECT count(*) FROM audit_events WHERE action = $1 AND resource_id = $2
		  AND context::text NOT LIKE '%urn:%' AND context::text NOT LIKE '%v1:%'
	`, action, k.job.StackID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (k control) rows(t *testing.T) (n int) {
	t.Helper()
	if err := k.pool.QueryRow(context.Background(), `SELECT count(*) FROM pulumi_states WHERE stack_id = $1`,
		k.job.StackID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestPulumiTransfer_RoundTripPreservesBytes(t *testing.T) {
	k := newTransfer(t)
	if res := k.upload(k.user, exported); res.Code != http.StatusNoContent {
		t.Fatalf("upload %d %s", res.Code, res.Body)
	}
	res := k.download(k.user, "")
	if res.Code != http.StatusOK || res.Body.String() != export(exported) {
		t.Fatalf("download %d %s", res.Code, res.Body)
	}
	if res.Header().Get(echo.HeaderCacheControl) != "no-store" ||
		!strings.HasPrefix(res.Header().Get(echo.HeaderContentDisposition), "attachment") {
		t.Fatalf("headers %v", res.Header())
	}
	if k.events(t, "pulumi.state.uploaded") != 1 || k.events(t, "pulumi.state.downloaded") != 1 {
		t.Fatal("missing audit")
	}
	v, err := Store{pool: k.pool}.Get(context.Background(), k.job.StackID)
	if err != nil || v.Revision != 1 || v.ResourceCount != 1 || v.Project != "project" || v.Name != "stack" {
		t.Fatalf("%+v %v", v, err)
	}
}

func TestPulumiTransfer_Authorization(t *testing.T) {
	k, other := newTransfer(t), newTransfer(t)
	member, viewer := k.member(t, "member"), k.member(t, "viewer")
	instance := k.member(t, "member")
	k.exec(t, `UPDATE users SET is_instance_admin = true WHERE id = $1`, instance)
	for name, res := range map[string]*httptest.ResponseRecorder{
		"member upload":   k.upload(member, exported),
		"viewer upload":   k.upload(viewer, exported),
		"member download": k.download(member, ""),
		"sa member":       k.download("sa:x", "member"),
		"outsider":        k.download(other.user, ""),
	} {
		if res.Code != http.StatusForbidden {
			t.Errorf("%s: %d", name, res.Code)
		}
	}
	foreign := k
	foreign.org = other.org
	if res := foreign.download(other.user, ""); res.Code != http.StatusNotFound {
		t.Errorf("cross-org: %d", res.Code)
	}
	if k.rows(t) != 0 {
		t.Fatal("refused caller wrote state")
	}
	if res := k.upload(instance, exported); res.Code != http.StatusNoContent {
		t.Fatalf("instance admin: %d %s", res.Code, res.Body)
	}
	if res := k.download("sa:x", "admin"); res.Code != http.StatusOK {
		t.Fatalf("sa admin: %d", res.Code)
	}
	if s, _ := k.status(t, member, ""); s.Capabilities.Transfer {
		t.Fatal("member offered transfer")
	}
	if s, _ := k.status(t, k.user, ""); !s.Capabilities.Transfer {
		t.Fatal("admin not offered transfer")
	}
}

func TestPulumiTransfer_RejectsBadExports(t *testing.T) {
	k := newTransfer(t)
	secret := `{"` + secretSigKey + `":"x","plaintext":"\"hunter2\""}`
	provider := `"secrets_providers":{"type":"passphrase","state":{"salt":"v1:x"}}`
	urn := `{"urn":"urn:pulumi:stack::project::t::a"`
	for name, body := range map[string]string{
		"not json":         `{`,
		"wrong version":    `{"version":2,"deployment":{}}`,
		"null deployment":  `{"version":3,"deployment":null}`,
		"other stack":      export(`{` + provider + `,"resources":[{"urn":"urn:pulumi:other::project::t::a"}]}`),
		"pending other":    export(`{"pending_operations":[{"type":"creating","resource":{"urn":"urn:pulumi:x::y::t::a"}}]}`),
		"service secrets":  export(`{"secrets_providers":{"type":"service"}}`),
		"no provider":      export(`{"resources":[` + urn + `}]}`),
		"plaintext secret": export(`{` + provider + `,"resources":[` + urn + `,"outputs":{"p":` + secret + `}}]}`),
	} {
		if res := k.call(http.MethodPut, uploadURL, k.user, "", body); res.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, res.Code, res.Body)
		} else if strings.Contains(res.Body.String(), "hunter2") {
			t.Errorf("%s echoes a secret", name)
		}
	}
	if res := k.call(http.MethodPut, "/checkpoint?project=project", k.user, "", export(`{}`)); res.Code != http.StatusBadRequest {
		t.Errorf("no name: %d", res.Code)
	}
	huge := export(`{"x":"` + strings.Repeat("a", maxBodyBytes) + `"}`)
	if res := k.call(http.MethodPut, uploadURL, k.user, "", huge); res.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized: %d", res.Code)
	}
	if res := k.download(k.user, ""); res.Code != http.StatusNotFound || k.rows(t) != 0 {
		t.Fatalf("state exists: %d", res.Code)
	}
}

func TestPulumiTransfer_NeverReplaces(t *testing.T) {
	k := newTransfer(t)
	pending := `{"pending_operations":[{"type":"creating","resource":{"urn":"urn:pulumi:stack::project::t::a"}}]}`
	if res := k.upload(k.user, pending); res.Code != http.StatusNoContent {
		t.Fatalf("%d %s", res.Code, res.Body)
	}
	if s, _ := k.status(t, k.user, ""); s.PendingCount != 1 {
		t.Fatalf("%+v", s)
	}
	if res := k.upload(k.user, exported); res.Code != http.StatusConflict {
		t.Fatalf("second upload: %d", res.Code)
	}
	// Destroyed: no resources, but the checkpoint has history.
	k.exec(t, `UPDATE pulumi_states SET revision = 5, resource_count = 0, pending_ops = 0 WHERE stack_id = $1`, k.job.StackID)
	if res := k.upload(k.user, exported); res.Code != http.StatusConflict {
		t.Fatalf("after destroy: %d", res.Code)
	}
}

func TestPulumiTransfer_InitRowAndBlocks(t *testing.T) {
	k := newTransfer(t)
	k.exec(t, `INSERT INTO pulumi_states (stack_id, former_stack_id, org_id, project, name)
		SELECT id, id, org_id, 'project', 'stack' FROM stacks WHERE id = $1`, k.job.StackID)
	review := uuid.NewString()
	k.exec(t, `INSERT INTO pulumi_adoption_requests (id, stack_id, org_id, project, name, reason, outcome)
		VALUES ($2, $1, $3, 'project', 'stack', 'r', 'corrupt')`, k.job.StackID, review, k.org)
	if res := k.upload(k.user, exported); res.Code != http.StatusConflict {
		t.Fatalf("legacy conflict: %d", res.Code)
	}
	k.exec(t, `UPDATE pulumi_adoption_requests SET outcome = 'missing_history' WHERE id = $1`, review)
	k.exec(t, `INSERT INTO pulumi_updates (stack_id, run_id, kind, dry_run, token_expires_at, lease_expires_at)
		VALUES ($1, $2, 'update', false, now() + interval '1 hour', now() + interval '1 minute')`, k.job.StackID, k.job.RunID)
	if res := k.upload(k.user, exported); res.Code != http.StatusConflict {
		t.Fatalf("live writer: %d", res.Code)
	}
	k.exec(t, `DELETE FROM pulumi_updates WHERE stack_id = $1`, k.job.StackID)
	if res := k.upload(k.user, exported); res.Code != http.StatusNoContent {
		t.Fatalf("init row: %d %s", res.Code, res.Body)
	}
	var open int
	if err := k.pool.QueryRow(context.Background(), `SELECT count(*) FROM pulumi_adoption_requests
		WHERE stack_id = $1 AND resolved_at IS NULL`, k.job.StackID).Scan(&open); err != nil || open != 0 {
		t.Fatalf("review left open: %d %v", open, err)
	}
}

func TestPulumiTransfer_ConcurrentWithAdoption(t *testing.T) {
	k := newTransfer(t)
	name := "crucible-" + k.job.StackID
	legacy := legacyLatest("project", name)
	reader := &legacyTestReader{objects: map[string][]byte{
		".pulumi/stacks/project/" + name + ".json": legacyFile(name, legacy),
	}}
	protocol := echo.New()
	NewHandler(k.pool, testSecret, NewLegacyAdopter(k.pool, reader)).Register(protocol.Group(RoutePrefix))
	uploaded := strings.ReplaceAll(exported, "urn:pulumi:stack::", "urn:pulumi:"+name+"::")
	done := make(chan int, 1)
	go func() {
		path := RoutePrefix + "/api/stacks/crucible/project/" + name
		done <- send(protocol, http.MethodGet, path, "token "+signed(t, k.job, testSecret), "", http.NoBody).Code
	}()
	res := k.call(http.MethodPut, "/checkpoint?project=project&name="+name, k.user, "", export(uploaded))
	if code := <-done; code != http.StatusOK {
		t.Fatalf("select: %d", code)
	}
	v, err := Store{pool: k.pool}.Export(context.Background(), k.job.StackID)
	if err != nil {
		t.Fatal(err)
	}
	// Whichever took the stack lock first owns the state.
	switch res.Code {
	case http.StatusNoContent:
		if string(v) != uploaded {
			t.Fatalf("upload overwritten: %s", v)
		}
	case http.StatusConflict:
		if string(v) != legacy {
			t.Fatalf("adoption overwritten: %s", v)
		}
	default:
		t.Fatalf("upload: %d %s", res.Code, res.Body)
	}
}

func TestPulumiTransfer_AuditFailureBlocksBoth(t *testing.T) {
	k := newTransfer(t)
	real := k.h.appendAudit
	failing := func(context.Context, pgx.Tx, audit.Event) (int64, error) {
		return 0, errors.New("audit unavailable")
	}
	k.h.appendAudit = failing
	if res := k.upload(k.user, exported); res.Code != http.StatusInternalServerError || k.rows(t) != 0 {
		t.Fatalf("upload without audit: %d", res.Code)
	}
	k.h.appendAudit = real
	if res := k.upload(k.user, exported); res.Code != http.StatusNoContent {
		t.Fatal(res.Code)
	}
	k.h.appendAudit = failing
	res := k.download(k.user, "")
	var body map[string]any
	if res.Code != http.StatusInternalServerError || json.Unmarshal(res.Body.Bytes(), &body) != nil || body["deployment"] != nil {
		t.Fatalf("download without audit: %d %s", res.Code, res.Body)
	}
}
