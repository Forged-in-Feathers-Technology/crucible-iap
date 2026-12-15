// SPDX-License-Identifier: AGPL-3.0-or-later

package storage

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// stubClient serves one S3 bucket holding at most one object. getETag lets a
// test replace the object between the metadata read and the body read.
func stubClient(t *testing.T, objectStatus, bucketStatus int, body, getETag string) *Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Trim(r.URL.Path, "/") == "state" {
			w.WriteHeader(bucketStatus)
			return
		}
		if objectStatus != http.StatusOK {
			w.WriteHeader(objectStatus)
			return
		}
		etag := "one"
		if r.Method == http.MethodGet {
			etag = getETag
		}
		w.Header().Set("ETag", `"`+etag+`"`)
		w.Header().Set("Last-Modified", time.Unix(0, 0).UTC().Add(time.Hour).Format(http.TimeFormat))
		w.Header().Set("Content-Length", fmt.Sprint(len(body)))
		if r.Method == http.MethodGet {
			_, _ = w.Write([]byte(body))
		}
	}))
	t.Cleanup(srv.Close)
	mc, err := minio.New(strings.TrimPrefix(srv.URL, "http://"), &minio.Options{
		Creds:      credentials.NewStaticV4("key", "secret", ""),
		Region:     "us-east-1",
		MaxRetries: 1,
	})
	if err != nil {
		t.Fatal(err)
	}
	return &Client{mc: mc, bucketState: "state"}
}

func TestLegacyPulumiRead(t *testing.T) {
	const ok, missing, denied = http.StatusOK, http.StatusNotFound, http.StatusForbidden
	for _, c := range []struct {
		name           string
		object, bucket int
		getETag        string
		limit          int64
		found, failed  bool
	}{
		{"found", ok, ok, "one", 10, true, false},
		{"missing object", missing, ok, "one", 10, false, false},
		{"missing bucket", missing, missing, "one", 10, false, true},
		{"denied bucket check", missing, denied, "one", 10, false, true},
		{"denied object", denied, ok, "one", 10, false, true},
		{"replaced during read", ok, ok, "two", 10, false, true},
		{"too large", ok, ok, "one", 3, false, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			client := stubClient(t, c.object, c.bucket, "state", c.getETag)
			got, err := client.ReadLegacyPulumi(context.Background(), ".pulumi/stacks/a.json", c.limit)
			if (got != nil) != c.found || (err != nil) != c.failed {
				t.Fatalf("got %v, err %v", got, err)
			}
			if c.found && string(got.Data) != "state" {
				t.Fatalf("data %q", got.Data)
			}
			if c.name == "too large" && !errors.Is(err, ErrLegacyPulumiTooLarge) {
				t.Fatalf("err %v", err)
			}
		})
	}
}
