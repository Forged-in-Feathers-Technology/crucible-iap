// SPDX-License-Identifier: AGPL-3.0-or-later
package state

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Vector "get-vanilla" from the public AWS SigV4 test suite.
func TestSignV4_AWSGetVanillaVector(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "http://example.amazonaws.com/", nil)
	req.Host = "example.amazonaws.com"
	creds := awsCreds{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY"}
	now := time.Date(2015, 8, 30, 12, 36, 0, 0, time.UTC)
	signV4(req, nil, creds, "us-east-1", "service", now)

	want := "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20150830/us-east-1/service/aws4_request, " +
		"SignedHeaders=host;x-amz-date, " +
		"Signature=5fa00fa31553b73ebf1942676e86291e8372ff2a2260956d9b8aae1d763fbf31"
	if got := req.Header.Get("Authorization"); got != want {
		t.Fatalf("Authorization mismatch\n got: %s\nwant: %s", got, want)
	}
}

func TestSignV4_SessionTokenIsSigned(t *testing.T) {
	req := httptest.NewRequest(http.MethodPost, "https://cloudcontrolapi.us-east-1.amazonaws.com/", nil)
	signV4(req, []byte("{}"), awsCreds{AccessKeyID: "A", SecretAccessKey: "S", SessionToken: "T"},
		"us-east-1", "cloudcontrolapi", time.Unix(0, 0))
	if req.Header.Get("X-Amz-Security-Token") != "T" {
		t.Fatal("session token header not set")
	}
	if !strings.Contains(req.Header.Get("Authorization"), "x-amz-security-token") {
		t.Fatalf("session token header not in SignedHeaders: %s", req.Header.Get("Authorization"))
	}
}
