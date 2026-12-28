// SPDX-License-Identifier: AGPL-3.0-or-later
package policy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Policy source is tenant input: it must not reach the network, the file system
// or the process environment through any compile path.
func TestPolicySourceHasNoOutsideAccess(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		_, _ = w.Write([]byte(`{"type":"object"}`))
	}))
	defer srv.Close()

	calls := map[string]string{
		"http.send":          `x := http.send({"method":"get","url":"` + srv.URL + `"})`,
		"net.lookup_ip_addr": `x := net.lookup_ip_addr("localhost")`,
		"opa.runtime":        `x := opa.runtime()`,
		"json.match_schema":  `x := json.match_schema({}, {"$ref":"` + srv.URL + `"})`,
		"json.verify_schema": `x := json.verify_schema({"$ref":"` + srv.URL + `"})`,
	}
	ctx := context.Background()
	e := NewEngine()
	for name, call := range calls {
		source := "package crucible.plan\nimport rego.v1\ndeny contains msg if {\n" + call + "\nmsg := sprintf(\"%v\", [x])\n}"
		compile := map[string]func() error{
			"Load": func() error { return e.Load(ctx, "id", "p", TypePostPlan, source) },
			"EvaluateSnapshot": func() error {
				_, _, err := e.EvaluateSnapshot(ctx, []VersionedPolicy{{ID: name, Name: "p", Type: TypePostPlan, Source: source, UpdatedAt: time.Now()}}, map[string]any{})
				return err
			},
			"EvaluateSource": func() error {
				_, err := e.EvaluateSource(ctx, TypePostPlan, source, map[string]any{})
				return err
			},
			"EvaluateSourceWithTrace": func() error {
				_, _, err := e.EvaluateSourceWithTrace(ctx, TypePostPlan, source, map[string]any{})
				return err
			},
		}
		for path, run := range compile {
			if err := run(); err == nil {
				t.Errorf("%s: %s compiled", path, name)
			}
		}
	}
	if n := hits.Load(); n != 0 {
		t.Errorf("policy made %d requests", n)
	}

	// Ordinary built-ins stay available.
	ok := "package crucible.plan\nimport rego.v1\ndeny contains msg if {\nnet.cidr_contains(\"10.0.0.0/8\", \"10.1.1.1\")\nmsg := upper(\"x\")\n}"
	res, err := e.EvaluateSource(ctx, TypePostPlan, ok, map[string]any{})
	if err != nil || !strings.Contains(strings.Join(res.Deny, ","), "X") {
		t.Fatalf("ordinary policy: %+v, %v", res, err)
	}
}
