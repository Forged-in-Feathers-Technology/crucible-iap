// SPDX-License-Identifier: AGPL-3.0-or-later
package statebackend

import (
	"context"
	"errors"
	"net/http"
	"testing"
)

type countingTransport struct{ requests int }

func (c *countingTransport) RoundTrip(*http.Request) (*http.Response, error) {
	c.requests++
	return nil, errors.New("no network in tests")
}

// A backend without its own keys must not borrow the server's.
func TestS3BackendNeverUsesServerCredentials(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "synthetic-server-key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "synthetic-server-secret")
	ctx := context.Background()
	rt := &countingTransport{}
	b := &S3Backend{cfg: S3Config{Region: "us-east-1", Bucket: "platform"}, client: &http.Client{Transport: rt}}

	_, getErr := b.GetState(ctx, "stack")
	for op, err := range map[string]error{
		"get":    getErr,
		"put":    b.PutState(ctx, "stack", []byte("{}")),
		"delete": b.DeleteState(ctx, "stack"),
	} {
		if err == nil || errors.Is(err, ErrNotFound) {
			t.Errorf("%s: err=%v, want a credentials error", op, err)
		}
	}
	if rt.requests != 0 {
		t.Errorf("sent %d requests", rt.requests)
	}
}
