// SPDX-License-Identifier: AGPL-3.0-or-later
package webhooks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	"github.com/ponack/crucible-iap/internal/githubapp"
	"github.com/ponack/crucible-iap/internal/secretstore"
)

const (
	githubAPIBase  = "https://api.github.com"
	prFilesPerPage = 100
	// GitHub returns at most 3000 files for a pull request. Reaching that many
	// means the list may be truncated, so it cannot be trusted for filtering.
	prFilesMaxPages = 30
)

var errPRFilesIncomplete = errors.New("pull request file list may be truncated")

// parseGitHubRepo extracts owner and repo from a github.com clone URL
// (https://github.com/o/r[.git] or git@github.com:o/r[.git]). ok is false for
// any other host.
func parseGitHubRepo(repoURL string) (owner, repo string, ok bool) {
	var host, path string
	if strings.HasPrefix(repoURL, "git@") {
		h, p, found := strings.Cut(strings.TrimPrefix(repoURL, "git@"), ":")
		if !found {
			return "", "", false
		}
		host, path = h, p
	} else {
		u, err := url.Parse(repoURL)
		if err != nil {
			return "", "", false
		}
		host, path = u.Host, u.Path
	}
	if !strings.EqualFold(host, "github.com") {
		return "", "", false
	}
	path = strings.TrimSuffix(strings.Trim(path, "/"), ".git")
	parts := strings.Split(path, "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
		return "", "", false
	}
	return parts[0], parts[1], true
}

// fetchGitHubPRFiles returns every path a pull request touches. A renamed file
// contributes both its new and its previous name, so a stack still sees a file
// that moved out of its directory (a push event reports those as removed).
// It returns errPRFilesIncomplete when the list may have been cut off.
func fetchGitHubPRFiles(ctx context.Context, client *http.Client, apiBase, token, owner, repo string, pr int) ([]string, error) {
	seen := make(map[string]struct{})
	var out []string
	add := func(p string) {
		if p == "" {
			return
		}
		if _, dup := seen[p]; dup {
			return
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}

	for page := 1; page <= prFilesMaxPages; page++ {
		endpoint := fmt.Sprintf("%s/repos/%s/%s/pulls/%d/files?per_page=%d&page=%d",
			apiBase, url.PathEscape(owner), url.PathEscape(repo), pr, prFilesPerPage, page)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}

		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		var files []struct {
			Filename         string `json:"filename"`
			PreviousFilename string `json:"previous_filename"`
		}
		if resp.StatusCode != http.StatusOK {
			body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
			resp.Body.Close()
			return nil, fmt.Errorf("github returned HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
		}
		err = json.NewDecoder(resp.Body).Decode(&files)
		resp.Body.Close()
		if err != nil {
			return nil, fmt.Errorf("decode pull request files: %w", err)
		}

		for _, f := range files {
			add(f.Filename)
			add(f.PreviousFilename)
		}
		if len(files) < prFilesPerPage {
			return out, nil
		}
	}
	return nil, errPRFilesIncomplete
}

// filesForPathFilter returns the files to match against a stack's trigger_paths.
// Push payloads list their files, so those are used as they are. A pull_request
// payload never does, so for a stack that has trigger_paths the list is fetched
// from the forge. The result is nil when no list is available, which lets the
// run through (see pathsMatchAnyGlob).
func (h *Handler) filesForPathFilter(ctx context.Context, stackID, forge, repoURL string, event *webhookEvent, triggerPaths []string) []string {
	if event.trigger == "pull_request" && len(triggerPaths) > 0 && len(event.changedFiles) == 0 {
		return h.prChangedFiles(ctx, stackID, forge, repoURL, event.prNumber)
	}
	return event.changedFiles
}

// prChangedFiles returns the files a pull request changes, for stacks whose
// trigger_paths need them. A pull_request webhook payload only carries counts
// and links, so the list has to be fetched from the forge.
//
// It returns nil whenever the list cannot be determined (unsupported forge,
// self-hosted GitHub, no credential, API error, truncated list). nil makes
// pathsMatchAnyGlob let the run through, the same as before this lookup
// existed, so a forge outage cannot stop pull request plans.
func (h *Handler) prChangedFiles(ctx context.Context, stackID, forge, repoURL string, prNumber int) []string {
	if forge != "github" || prNumber == 0 {
		return nil
	}
	owner, repo, ok := parseGitHubRepo(repoURL)
	if !ok {
		return nil
	}

	var baseURL string
	if err := h.pool.QueryRow(ctx,
		`SELECT COALESCE(vcs_base_url,'') FROM stacks WHERE id = $1`, stackID).Scan(&baseURL); err != nil {
		slog.Warn("webhooks: pr path filter skipped: load stack", "stack_id", stackID, "err", err)
		return nil
	}
	if baseURL != "" {
		// Self-hosted GitHub uses a different API root; not supported yet.
		slog.Warn("webhooks: pr path filter skipped: custom vcs_base_url", "stack_id", stackID)
		return nil
	}

	files, err := fetchGitHubPRFiles(ctx, h.httpClient, h.githubAPI, h.vcsToken(ctx, stackID), owner, repo, prNumber)
	if err != nil {
		slog.Warn("webhooks: pr path filter skipped: could not list changed files; running stack",
			"stack_id", stackID, "pr", prNumber, "err", err)
		return nil
	}
	return files
}

// vcsToken resolves the credential for calling the forge API, in the same order
// a run uses to clone: the stack's VCS integration token, replaced by a freshly
// minted GitHub App installation token when the stack is bound to one.
func (h *Handler) vcsToken(ctx context.Context, stackID string) string {
	if h.vault == nil {
		return ""
	}
	token, err := secretstore.LoadVCSToken(ctx, h.pool, h.vault, stackID)
	if err != nil {
		slog.Warn("webhooks: load VCS token", "stack_id", stackID, "err", err)
	}
	if tok, err := githubapp.CloneToken(ctx, h.pool, h.vault, stackID); err != nil {
		slog.Warn("webhooks: mint GitHub App token", "stack_id", stackID, "err", err)
	} else if tok != "" {
		token = tok
	}
	return token
}
