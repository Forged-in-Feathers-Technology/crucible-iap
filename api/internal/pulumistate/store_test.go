// SPDX-License-Identifier: AGPL-3.0-or-later

package pulumistate

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

func TestCheckpointRawRoundTrip(t *testing.T) {
	f := newFixture(t, true)
	path, token := f.lease(t)
	raw := `{"unknown":"<&", "resources":[{"urn":"a"}], "pending_operations":[{"type":"creating"}]}`
	res := send(f.e, http.MethodPatch, path+"/checkpoint", token, "", strings.NewReader(`{"version":3,"deployment":`+raw+`}`))
	if res.Code != http.StatusOK {
		t.Fatalf("write status %d: %s", res.Code, res.Body)
	}
	got := f.do(t, http.MethodGet, testPath+"/export", "")
	if got.Code != http.StatusOK || got.Body.String() != `{"version":3,"deployment":`+raw+`}` {
		t.Fatalf("want original deployment bytes; got %d %s", got.Code, got.Body)
	}
	s, err := (Store{f.pool}).Get(context.Background(), f.job.StackID)
	if err != nil || s.Revision != 1 || s.ResourceCount != 1 || s.PendingOps != 1 {
		t.Fatalf("incorrect counters: %+v %v", s, err)
	}
}
