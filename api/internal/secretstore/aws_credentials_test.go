// SPDX-License-Identifier: AGPL-3.0-or-later
package secretstore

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

// An integration without its own keys must not borrow the server's.
func TestAWSSecretsNeverUseServerCredentials(t *testing.T) {
	t.Setenv("AWS_ACCESS_KEY_ID", "synthetic-server-key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "synthetic-server-secret")
	for name, cfg := range map[string]AWSConfig{
		"no keys":     {},
		"only id":     {AccessKeyID: "tenant"},
		"only secret": {SecretAccessKey: "tenant"},
	} {
		cfg.Region, cfg.SecretNames = "us-east-1", []string{"platform/secret"}
		rt := &countingTransport{}
		p := &AWSProvider{cfg: cfg, client: &http.Client{Transport: rt}}
		if _, err := p.FetchSecrets(context.Background()); err == nil || rt.requests != 0 {
			t.Errorf("%s: err=%v, requests=%d", name, err, rt.requests)
		}
	}
}
