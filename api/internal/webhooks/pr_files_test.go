// SPDX-License-Identifier: AGPL-3.0-or-later
package webhooks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"
)

type fakeFile struct {
	Filename         string `json:"filename"`
	PreviousFilename string `json:"previous_filename,omitempty"`
}

// prFilesServer serves GET /repos/o/r/pulls/7/files from all, paged the way
// GitHub pages it, and records the Authorization header it last saw.
func prFilesServer(t *testing.T, all []fakeFile, lastAuth *atomic.Value) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/repos/o/r/pulls/7/files" {
			http.NotFound(w, r)
			return
		}
		if lastAuth != nil {
			lastAuth.Store(r.Header.Get("Authorization"))
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		per, _ := strconv.Atoi(r.URL.Query().Get("per_page"))
		if page < 1 || per < 1 {
			http.Error(w, "bad paging", http.StatusBadRequest)
			return
		}
		start := (page - 1) * per
		end := start + per
		if start > len(all) {
			start = len(all)
		}
		if end > len(all) {
			end = len(all)
		}
		_ = json.NewEncoder(w).Encode(all[start:end])
	}))
}

func TestFetchGitHubPRFiles(t *testing.T) {
	ctx := context.Background()

	t.Run("collects files across pages", func(t *testing.T) {
		var all []fakeFile
		for i := 0; i < 250; i++ {
			all = append(all, fakeFile{Filename: fmt.Sprintf("dir/file%03d.tf", i)})
		}
		srv := prFilesServer(t, all, nil)
		defer srv.Close()

		got, err := fetchGitHubPRFiles(ctx, srv.Client(), srv.URL, "", "o", "r", 7)
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != 250 {
			t.Fatalf("got %d files, want 250", len(got))
		}
	})

	t.Run("a rename contributes old and new path", func(t *testing.T) {
		srv := prFilesServer(t, []fakeFile{
			{Filename: "zone/imports.tf", PreviousFilename: "dns/imports.tf"},
			{Filename: "zone/main.tf"},
		}, nil)
		defer srv.Close()

		got, err := fetchGitHubPRFiles(ctx, srv.Client(), srv.URL, "", "o", "r", 7)
		if err != nil {
			t.Fatal(err)
		}
		want := map[string]bool{"zone/imports.tf": true, "dns/imports.tf": true, "zone/main.tf": true}
		if len(got) != len(want) {
			t.Fatalf("got %v", got)
		}
		for _, p := range got {
			if !want[p] {
				t.Fatalf("unexpected path %q in %v", p, got)
			}
		}
	})

	t.Run("sends the token as a bearer credential", func(t *testing.T) {
		var auth atomic.Value
		srv := prFilesServer(t, []fakeFile{{Filename: "a.tf"}}, &auth)
		defer srv.Close()

		if _, err := fetchGitHubPRFiles(ctx, srv.Client(), srv.URL, "tok123", "o", "r", 7); err != nil {
			t.Fatal(err)
		}
		if got := auth.Load(); got != "Bearer tok123" {
			t.Fatalf("Authorization = %v", got)
		}
	})

	t.Run("sends no Authorization header without a token", func(t *testing.T) {
		var auth atomic.Value
		srv := prFilesServer(t, []fakeFile{{Filename: "a.tf"}}, &auth)
		defer srv.Close()

		if _, err := fetchGitHubPRFiles(ctx, srv.Client(), srv.URL, "", "o", "r", 7); err != nil {
			t.Fatal(err)
		}
		if got := auth.Load(); got != "" {
			t.Fatalf("Authorization = %v, want empty", got)
		}
	})

	t.Run("a full 3000-file list is reported as possibly truncated", func(t *testing.T) {
		all := make([]fakeFile, prFilesMaxPages*prFilesPerPage)
		for i := range all {
			all[i] = fakeFile{Filename: fmt.Sprintf("f%04d", i)}
		}
		srv := prFilesServer(t, all, nil)
		defer srv.Close()

		_, err := fetchGitHubPRFiles(ctx, srv.Client(), srv.URL, "", "o", "r", 7)
		if !errors.Is(err, errPRFilesIncomplete) {
			t.Fatalf("err = %v, want errPRFilesIncomplete", err)
		}
	})

	t.Run("an HTTP error is returned", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "nope", http.StatusForbidden)
		}))
		defer srv.Close()

		if _, err := fetchGitHubPRFiles(ctx, srv.Client(), srv.URL, "", "o", "r", 7); err == nil {
			t.Fatal("expected an error")
		}
	})
}

// The fetched list feeds the same glob check a push uses: the stack whose
// directory the PR does not touch is filtered out.
func TestPRFilesDriveTriggerPaths(t *testing.T) {
	srv := prFilesServer(t, []fakeFile{
		{Filename: "util/cloudflare/zones/example.com/dns/records.tf"},
	}, nil)
	defer srv.Close()

	files, err := fetchGitHubPRFiles(context.Background(), srv.Client(), srv.URL, "", "o", "r", 7)
	if err != nil {
		t.Fatal(err)
	}
	if !pathsMatchAnyGlob([]string{"util/cloudflare/zones/example.com/dns/**"}, files) {
		t.Error("dns stack should match")
	}
	if pathsMatchAnyGlob([]string{"util/cloudflare/zones/example.com/zone/**"}, files) {
		t.Error("zone stack should not match")
	}
	if pathsMatchAnyGlob([]string{"util/test/**"}, files) {
		t.Error("test stack should not match")
	}
}

func TestParseGitHubRepo(t *testing.T) {
	tests := []struct {
		in          string
		owner, repo string
		ok          bool
	}{
		{"https://github.com/acme/infra.git", "acme", "infra", true},
		{"https://github.com/acme/infra", "acme", "infra", true},
		{"https://github.com/acme/infra/", "acme", "infra", true},
		{"git@github.com:acme/infra.git", "acme", "infra", true},
		{"https://GitHub.com/acme/infra.git", "acme", "infra", true},
		{"https://gitlab.com/acme/infra.git", "", "", false},
		{"https://github.example.com/acme/infra.git", "", "", false},
		{"https://github.com/acme", "", "", false},
		{"https://github.com/acme/infra/extra", "", "", false},
		{"git@github.com", "", "", false},
		{"", "", "", false},
	}
	for _, tc := range tests {
		owner, repo, ok := parseGitHubRepo(tc.in)
		if owner != tc.owner || repo != tc.repo || ok != tc.ok {
			t.Errorf("parseGitHubRepo(%q) = %q, %q, %v; want %q, %q, %v",
				tc.in, owner, repo, ok, tc.owner, tc.repo, tc.ok)
		}
	}
}
