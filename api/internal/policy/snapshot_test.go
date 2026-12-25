// SPDX-License-Identifier: AGPL-3.0-or-later
package policy

import (
	"context"
	"sync"
	"testing"
	"time"
)

func TestPolicySnapshot_UnchangedVersion(t *testing.T) {
	ctx := context.Background()
	e := NewEngine()
	source := VersionedPolicy{ID: "p", Name: "cached", Type: TypePostPlan, Source: `package crucible
plan := {"deny":[],"warn":[]}`, UpdatedAt: time.Now()}
	p, err := e.prepareVersion(ctx, source)
	if err != nil {
		t.Fatal(err)
	}
	p2, err := e.prepareVersion(ctx, source)
	if err != nil || p != p2 {
		t.Fatalf("unchanged version recompiled: %v", err)
	}
	source.UpdatedAt = source.UpdatedAt.Add(time.Second)
	source.Source = `package crucible
plan := {"deny":["changed"],"warn":[]}`
	changed, err := e.prepareVersion(ctx, source)
	if err != nil || changed == p {
		t.Fatalf("changed version not rebuilt: %v", err)
	}
	source.UpdatedAt = source.UpdatedAt.Add(time.Second)
	source.Source = "invalid"
	if _, err := e.prepareVersion(ctx, source); err == nil {
		t.Fatal("invalid version accepted")
	}
	if e.policies["p"] != changed {
		t.Fatal("compile failure replaced good cache")
	}
	if err := e.Load(ctx, "p", "old", TypePostPlan, `package crucible
plan := {"deny":[],"warn":[]}`); err != nil {
		t.Fatal(err)
	}
	if !e.policies["p"].updatedAt.IsZero() {
		t.Fatal("Load retained database version metadata")
	}
	e.Unload("p")
	if _, ok := e.policies["p"]; ok {
		t.Fatal("Unload retained cache")
	}
}
func TestPolicySnapshot_ConcurrentVersions(t *testing.T) {
	ctx := context.Background()
	e := NewEngine()
	allow := VersionedPolicy{ID: "same", Name: "same", Type: TypePostPlan, Source: `package crucible
plan := {"deny":[],"warn":[]}`, UpdatedAt: time.Now()}
	deny := allow
	deny.Source = `package crucible
plan := {"deny":["new"],"warn":[]}`
	deny.UpdatedAt = allow.UpdatedAt.Add(time.Second)
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for n := 0; n < 5; n++ {
				source := allow
				want := true
				if i%2 != 0 {
					source = deny
					want = false
				}
				got, records, err := e.EvaluateSnapshot(ctx, []VersionedPolicy{source}, map[string]any{})
				if err != nil || got.Allow != want || len(records) != 1 {
					t.Errorf("version=%v allow=%v records=%d err=%v", source.UpdatedAt, got.Allow, len(records), err)
					return
				}
			}
		}(i)
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		for i := 0; i < 8; i++ {
			_ = e.Load(ctx, "same", "boot", TypePostPlan, allow.Source)
			e.Unload("same")
		}
	}()
	wg.Wait()
}
