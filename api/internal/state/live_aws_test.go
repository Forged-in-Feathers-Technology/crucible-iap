// SPDX-License-Identifier: AGPL-3.0-or-later
package state

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

const identityState = `{"resources":[
 {"mode":"managed","type":"aws_s3_bucket","name":"logs","instances":[{"attributes":{"id":"my-logs"}}]},
 {"mode":"managed","type":"aws_instance","name":"web","module":"module.app","instances":[
   {"index_key":0,"attributes":{"id":"i-aaa"}},{"index_key":1,"attributes":{"id":"i-bbb"}}]},
 {"mode":"managed","type":"aws_vpc","name":"noid","instances":[{"attributes":{}}]}
]}`

func TestResourceIdentity(t *testing.T) {
	tests := []struct {
		name, address, mode, index string
		wantType, wantID           string
		wantErr                    error
	}{
		{"plain", "aws_s3_bucket.logs", "", "", "aws_s3_bucket", "my-logs", nil},
		{"module first instance", "module.app.aws_instance.web", "managed", "", "aws_instance", "i-aaa", nil},
		{"module indexed instance", "module.app.aws_instance.web", "managed", "1", "aws_instance", "i-bbb", nil},
		{"no id", "aws_vpc.noid", "", "", "aws_vpc", "", errLiveNoIdentifier},
		{"unknown address", "aws_s3_bucket.other", "", "", "", "", errResourceNotFound},
		{"wrong mode", "aws_s3_bucket.logs", "data", "", "", "", errResourceNotFound},
		{"unknown index", "module.app.aws_instance.web", "", "7", "", "", errResourceNotFound},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gt, gid, err := resourceIdentity([]byte(identityState), tt.address, tt.mode, tt.index)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			if gt != tt.wantType || gid != tt.wantID {
				t.Fatalf("got (%q,%q), want (%q,%q)", gt, gid, tt.wantType, tt.wantID)
			}
		})
	}
	if _, _, err := resourceIdentity([]byte("{"), "x", "", ""); err == nil {
		t.Fatal("invalid JSON should error")
	}
}

func TestAWSFromEnv(t *testing.T) {
	c, region, err := awsFromEnv([]string{"AWS_ACCESS_KEY_ID=AK", "AWS_SECRET_ACCESS_KEY=SK=with=equals", "AWS_DEFAULT_REGION=eu-west-1", "AWS_SESSION_TOKEN=T"})
	if err != nil || c.AccessKeyID != "AK" || c.SecretAccessKey != "SK=with=equals" || c.SessionToken != "T" || region != "eu-west-1" {
		t.Fatalf("got %+v %q %v", c, region, err)
	}
	if _, r, _ := awsFromEnv([]string{"AWS_ACCESS_KEY_ID=A", "AWS_SECRET_ACCESS_KEY=S", "AWS_REGION=us-east-2", "AWS_DEFAULT_REGION=eu-west-1"}); r != "us-east-2" {
		t.Fatalf("AWS_REGION should win, got %q", r)
	}
	if _, _, err := awsFromEnv([]string{"AWS_DEFAULT_REGION=us-east-1"}); !errors.Is(err, errLiveNoCredentials) {
		t.Fatalf("want errLiveNoCredentials, got %v", err)
	}
	if _, _, err := awsFromEnv([]string{"AWS_ACCESS_KEY_ID=A", "AWS_SECRET_ACCESS_KEY=S"}); !errors.Is(err, errLiveNoRegion) {
		t.Fatalf("want errLiveNoRegion, got %v", err)
	}
}

func TestCloudControlTypesAreWellFormed(t *testing.T) {
	for tf, cfn := range cloudControlTypes {
		if !strings.HasPrefix(tf, "aws_") {
			t.Errorf("%s: not an aws_ type", tf)
		}
		if parts := strings.Split(cfn, "::"); len(parts) != 3 || parts[0] != "AWS" {
			t.Errorf("%s -> %s: not AWS::Service::Type", tf, cfn)
		}
	}
}

func TestCloudControlGet(t *testing.T) {
	var gotTarget, gotCT, gotAuth, gotToken string
	var gotBody map[string]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotTarget, gotCT = r.Header.Get("X-Amz-Target"), r.Header.Get("Content-Type")
		gotAuth, gotToken = r.Header.Get("Authorization"), r.Header.Get("X-Amz-Security-Token")
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &gotBody)
		_, _ = w.Write([]byte(`{"TypeName":"AWS::S3::Bucket","ResourceDescription":{"Identifier":"my-logs","Properties":"{\"BucketName\":\"my-logs\"}"}}`))
	}))
	defer srv.Close()
	old := cloudControlEndpoint
	cloudControlEndpoint = func(string) string { return srv.URL + "/" }
	defer func() { cloudControlEndpoint = old }()

	props, err := cloudControlGet(context.Background(), awsCreds{AccessKeyID: "AK", SecretAccessKey: "SK", SessionToken: "TOK"},
		"us-east-1", "AWS::S3::Bucket", "my-logs")
	if err != nil {
		t.Fatal(err)
	}
	if string(props) != `{"BucketName":"my-logs"}` {
		t.Fatalf("props = %s", props)
	}
	if gotTarget != "CloudApiService.GetResource" || gotCT != "application/x-amz-json-1.0" || gotToken != "TOK" {
		t.Fatalf("headers: target=%q ct=%q token=%q", gotTarget, gotCT, gotToken)
	}
	if gotBody["TypeName"] != "AWS::S3::Bucket" || gotBody["Identifier"] != "my-logs" {
		t.Fatalf("body = %v", gotBody)
	}
	if !strings.Contains(gotAuth, "Credential=AK/") || !strings.Contains(gotAuth, "/us-east-1/cloudcontrolapi/aws4_request") {
		t.Fatalf("Authorization = %s", gotAuth)
	}
}

func TestCloudControlGet_AWSError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"__type":"com.amazon.cloudcontrol#ResourceNotFoundException","message":"not there"}`))
	}))
	defer srv.Close()
	old := cloudControlEndpoint
	cloudControlEndpoint = func(string) string { return srv.URL + "/" }
	defer func() { cloudControlEndpoint = old }()

	_, err := cloudControlGet(context.Background(), awsCreds{AccessKeyID: "A", SecretAccessKey: "S"}, "us-east-1", "AWS::S3::Bucket", "x")
	var ae *awsAPIError
	if !errors.As(err, &ae) || ae.Code != "ResourceNotFoundException" || ae.Message != "not there" {
		t.Fatalf("err = %#v", err)
	}
}
