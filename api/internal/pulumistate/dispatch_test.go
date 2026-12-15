// SPDX-License-Identifier: AGPL-3.0-or-later

package pulumistate

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/ponack/crucible-iap/internal/testutil"
)

func TestSelect(t *testing.T) {
	broken := errors.New("decrypt")
	for name, tc := range map[string]struct {
		sources []EnvSource
		want    Selection
		fails   bool
	}{
		"nothing set":      {nil, Selection{}, false},
		"last value wins":  {[]EnvSource{{Env: []string{"PULUMI_BACKEND_URL=s3://a", "PULUMI_BACKEND_URL=s3://b"}}}, Selection{URL: "s3://b"}, false},
		"blank override":   {[]EnvSource{{Env: []string{"PULUMI_BACKEND_URL=s3://a"}}, {Env: []string{"PULUMI_BACKEND_URL=  "}}}, Selection{}, false},
		"exact key only":   {[]EnvSource{{Env: []string{"pulumi_backend_url=s3://a"}}}, Selection{}, false},
		"bytes preserved":  {[]EnvSource{{Env: []string{"PULUMI_BACKEND_URL= s3://a "}}}, Selection{URL: " s3://a "}, false},
		"custom stack":     {[]EnvSource{{Env: []string{"CRUCIBLE_PULUMI_STACK=prod"}}}, Selection{CustomKey: true}, false},
		"failed source":    {[]EnvSource{{Err: broken}}, Selection{}, true},
		"failed above":     {[]EnvSource{{Env: []string{"PULUMI_BACKEND_URL=s3://a"}}, {Err: broken}}, Selection{}, true},
		"decided above it": {[]EnvSource{{Err: broken}, {Env: []string{"PULUMI_BACKEND_URL=s3://a", "CRUCIBLE_PULUMI_STACK=p"}}}, Selection{URL: "s3://a", CustomKey: true}, false},
	} {
		got, err := Select(tc.sources...)
		if (err != nil) != tc.fails || got != tc.want {
			t.Errorf("%s: got %+v, %v", name, got, err)
		}
	}
}

type gateFixture struct {
	t     *testing.T
	pool  *pgxpool.Pool
	stack string
}

func newGate(t *testing.T) gateFixture {
	t.Helper()
	pool := testutil.Pool(t)
	stack := testutil.InsertStack(t, pool, testutil.InsertOrg(t, pool))
	g := gateFixture{t, pool, stack}
	g.exec(`UPDATE stacks SET tool = 'pulumi' WHERE id = $1`, stack)
	return g
}

func (g gateFixture) exec(sql string, args ...any) {
	g.t.Helper()
	if _, err := g.pool.Exec(context.Background(), sql, args...); err != nil {
		g.t.Fatal(err)
	}
}

func (g gateFixture) run() string {
	g.t.Helper()
	return testutil.InsertRun(g.t, g.pool, g.stack, "preparing", "tracked")
}

func (g gateFixture) dispatch(run, phase, url string) (bool, error) {
	return PrepareDispatch(context.Background(), g.pool, Dispatch{
		StackID: g.stack, RunID: run, Phase: phase, Selection: Selection{URL: url},
		Expires: time.Now().Add(time.Hour).Truncate(time.Second),
	})
}

func (g gateFixture) want(run, phase, url string, expect error) {
	g.t.Helper()
	if _, err := g.dispatch(run, phase, url); !errors.Is(err, expect) {
		g.t.Fatalf("%s %q: got %v, want %v", phase, url, err, expect)
	}
}

// managedState gives the stack a checkpoint that is worth protecting.
func (g gateFixture) managedState() {
	g.t.Helper()
	g.exec(`
		INSERT INTO pulumi_states (stack_id, former_stack_id, org_id, project, name, revision, resource_count)
		SELECT id, id, org_id, 'p', 'n', 3, 1 FROM stacks WHERE id = $1
	`, g.stack)
}

// approve is what the operator route records for the open proposal.
func (g gateFixture) approve() {
	g.t.Helper()
	g.exec(`
		UPDATE stacks s SET pulumi_approved_mode = r.target_mode, pulumi_approved_fingerprint = r.target_fingerprint,
		  pulumi_approved_revision = r.expected_revision, pulumi_approved_epoch = r.source_epoch
		FROM pulumi_backend_switch_requests r WHERE r.stack_id = s.id AND s.id = $1
	`, g.stack)
}

func (g gateFixture) proposal() string {
	g.t.Helper()
	var id string
	if err := g.pool.QueryRow(context.Background(),
		`SELECT id FROM pulumi_backend_switch_requests WHERE stack_id = $1`, g.stack).Scan(&id); err != nil {
		g.t.Fatal(err)
	}
	return id
}

func TestDispatchBindsApplyToPreview(t *testing.T) {
	g := newGate(t)
	run := g.run()
	g.want(run, "apply", "", errFreshPreview) // confirmed before the gate existed
	if managed, err := g.dispatch(run, "preview", ""); err != nil || !managed {
		t.Fatalf("managed preview: %v %v", managed, err)
	}
	g.want(run, "preview", "", nil) // a retry is idempotent
	g.want(run, "preview", "s3://other", errFreshPreview)
	g.want(run, "apply", "s3://other", errFreshPreview)
	_, err := PrepareDispatch(context.Background(), g.pool, Dispatch{
		StackID: g.stack, RunID: run, Phase: "apply", Selection: Selection{CustomKey: true},
	})
	if !errors.Is(err, errFreshPreview) {
		t.Fatalf("stack name changed between preview and apply: %v", err)
	}
	if managed, err := g.dispatch(run, "apply", ""); err != nil || !managed {
		t.Fatalf("managed apply: %v %v", managed, err)
	}
}

func TestDispatchExternalApplyIsFenced(t *testing.T) {
	g := newGate(t)
	first, second := g.run(), g.run()
	g.want(first, "preview", "s3://a", nil)
	g.want(second, "preview", "s3://a", nil)
	if managed, err := g.dispatch(first, "apply", "s3://a"); err != nil || managed {
		t.Fatalf("external apply: %v %v", managed, err)
	}
	g.want(first, "apply", "s3://a", errDispatched)
	g.want(second, "apply", "s3://a", ErrStateBusy)

	// Neither cancellation nor expiry proves the runner stopped.
	g.exec(`UPDATE runs SET status = 'canceled', pulumi_dispatch_expires_at = now() - interval '1 hour' WHERE id = $1`, first)
	g.want(g.run(), "preview", "", ErrStateBusy)

	if err := FinishDispatch(context.Background(), g.pool, first); err != nil {
		t.Fatal(err)
	}
	g.want(g.run(), "preview", "", errSwitchPending)
	g.want(second, "apply", "s3://a", nil)
}

func TestDispatchSwitchNeedsMatchingApproval(t *testing.T) {
	g := newGate(t)
	g.managedState()
	g.want(g.run(), "preview", "", nil)

	g.want(g.run(), "preview", "s3://a", errSwitchPending)
	first := g.proposal()
	g.want(g.run(), "preview", "s3://a", errSwitchPending)
	if g.proposal() != first {
		t.Fatal("identical retry replaced the proposal")
	}
	g.approve()
	g.exec(`UPDATE pulumi_states SET revision = revision + 1 WHERE stack_id = $1`, g.stack)
	g.want(g.run(), "preview", "s3://a", errSwitchPending) // approval was for an older checkpoint
	if g.proposal() == first {
		t.Fatal("changed revision kept the old proposal")
	}
	g.approve()
	g.want(g.run(), "preview", "s3://a", nil)

	g.want(g.run(), "preview", "s3://b", errSwitchPending) // another destination
	g.want(g.run(), "preview", "", errSwitchPending)       // the kept checkpoint may be stale
	g.approve()
	g.want(g.run(), "preview", "", nil)
	var epoch int64
	if err := g.pool.QueryRow(context.Background(),
		`SELECT pulumi_backend_epoch FROM stacks WHERE id = $1`, g.stack).Scan(&epoch); err != nil || epoch != 2 {
		t.Fatalf("epoch = %d, %v", epoch, err)
	}
}

func TestDispatchRefreshedCheckpointReturnsWithoutApproval(t *testing.T) {
	g := newGate(t)
	g.want(g.run(), "preview", "s3://a", nil)
	g.managedState()
	g.exec(`UPDATE pulumi_states SET source = 'uploaded', updated_at = clock_timestamp() WHERE stack_id = $1`, g.stack)
	g.want(g.run(), "preview", "", nil)
}

func TestDispatchConcurrentOverridesAcceptOne(t *testing.T) {
	g := newGate(t)
	runs := []string{g.run(), g.run()}
	errs := make([]error, len(runs))
	var wg sync.WaitGroup
	for i, url := range []string{"s3://a", "s3://b"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[i] = g.dispatch(runs[i], "preview", url)
		}()
	}
	wg.Wait()
	if (errs[0] == nil) == (errs[1] == nil) {
		t.Fatalf("want exactly one accepted: %v / %v", errs[0], errs[1])
	}
}

func TestManagedRoutesRequireCurrentManagedDispatch(t *testing.T) {
	for name, sql := range map[string]string{
		"external dispatch": `UPDATE runs SET pulumi_dispatch_mode = 'external' WHERE id = $1`,
		"no dispatch":       `UPDATE runs SET pulumi_dispatch_mode = NULL WHERE id = $1`,
		"old epoch":         `UPDATE stacks SET pulumi_backend_epoch = 9 WHERE id = (SELECT stack_id FROM runs WHERE id = $1)`,
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, true)
			if _, err := f.pool.Exec(context.Background(), sql, f.job.RunID); err != nil {
				t.Fatal(err)
			}
			res := f.do(t, http.MethodPost, testPath+"/update", `{"options":{"dryRun":false}}`)
			assertPulumiError(t, res, http.StatusUnauthorized)
			if strings.Contains(res.Body.String(), "updateID") {
				t.Fatal("update created")
			}
		})
	}
}

func TestRefusedRunIsNotStackHistory(t *testing.T) {
	g := newGate(t)
	ctx := context.Background()
	history := func() *time.Time {
		tx, err := g.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer tx.Rollback(ctx)
		var org string
		if err := tx.QueryRow(ctx, `SELECT org_id FROM stacks WHERE id = $1`, g.stack).Scan(&org); err != nil {
			t.Fatal(err)
		}
		ev, err := loadLegacyEvidence(ctx, tx, org, g.stack, "", "p", "n")
		if err != nil {
			t.Fatal(err)
		}
		return ev.HistoryAt
	}
	refused := g.run()
	g.exec(`UPDATE runs SET status = 'failed', started_at = now(), finished_at = now() WHERE id = $1`, refused)
	if history() == nil {
		t.Fatal("fixture run should count before it is marked")
	}
	if err := MarkRefused(ctx, g.pool, refused); err != nil {
		t.Fatal(err)
	}
	if history() != nil {
		t.Fatal("a refused run counts as history")
	}
}
