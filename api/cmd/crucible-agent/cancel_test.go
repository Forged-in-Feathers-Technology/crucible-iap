// SPDX-License-Identifier: AGPL-3.0-or-later
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/ponack/crucible-iap/internal/config"
	"github.com/ponack/crucible-iap/internal/runner"
	"github.com/ponack/crucible-iap/internal/testutil/dockerfake"
)

const agentTestRun = "09fb340f-9169-4538-bbe1-754eeb59f9a0"
const agentTestJobToken = "private-job-token-must-not-appear"

type safeLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *safeLog) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}
func (b *safeLog) String() string { b.mu.Lock(); defer b.mu.Unlock(); return b.buf.String() }

type agentAPI struct {
	server       *httptest.Server
	statusCode   int
	statusBody   string
	disconnected bool
	statusCalls  atomic.Int32
	canceled     atomic.Bool
	mu           sync.Mutex
	log          string
	reports      []finishReport
	wrongAuth    bool
}

func newAgentAPI(t *testing.T, code int, body string) *agentAPI {
	t.Helper()
	a := &agentAPI{statusCode: code, statusBody: body}
	a.server = httptest.NewServer(http.HandlerFunc(a.serve))
	t.Cleanup(a.server.Close)
	return a
}
func (a *agentAPI) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		a.statusCalls.Add(1)
		if r.Header.Get("Authorization") != "Bearer "+agentTestJobToken || r.URL.Path != "/api/v1/internal/runs/"+agentTestRun+"/status" {
			a.mu.Lock()
			a.wrongAuth = true
			a.mu.Unlock()
		}
		if a.disconnected {
			c, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = c.Close()
			}
			return
		}
		w.WriteHeader(a.statusCode)
		if a.canceled.Load() {
			_, _ = io.WriteString(w, `{"status":"canceled"}`)
		} else {
			_, _ = io.WriteString(w, a.statusBody)
		}
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if strings.HasSuffix(r.URL.Path, "/log") {
		body, _ := io.ReadAll(r.Body)
		a.log = string(body)
	}
	if strings.HasSuffix(r.URL.Path, "/finish") {
		var report finishReport
		_ = json.NewDecoder(r.Body).Decode(&report)
		a.reports = append(a.reports, report)
	}
	w.WriteHeader(204)
}
func agentSpec() jobSpec {
	return jobSpec{RunID: agentTestRun, StackID: "stack", Tool: "opentofu", RunType: "tracked", JobToken: agentTestJobToken, RepoURL: "https://example.test/repo.git", APIURL: "http://wrong-api.invalid"}
}
func agentRunner(d runner.DockerAPI) *runner.Runner {
	return runner.NewWithDocker(d, &config.Config{RunnerDefaultImage: defaultRunnerImage, RunnerJobTimeoutMinutes: 1})
}
func captureAgentLog(t *testing.T) *safeLog {
	t.Helper()
	var b safeLog
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&b, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &b
}
func TestExecuteRun_CancelStopsContainer(t *testing.T) {
	a := newAgentAPI(t, 200, `{"status":"planning"}`)
	d := dockerfake.New(0)
	d.KeepRunning = true
	done := make(chan struct{})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	go func() { executeRun(ctx, a.server.URL, "org", "pool-token", agentRunner(d), agentSpec()); close(done) }()
	deadline := time.Now().Add(3 * time.Second)
	for d.Starts() == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if d.Starts() == 0 {
		t.Fatal("container never started")
	}
	a.canceled.Store(true)
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("canceled agent container did not stop within 10s")
	}
	assertAgentCanceled(t, a, d)
}

func assertAgentCanceled(t *testing.T, a *agentAPI, d *dockerfake.Engine) {
	t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.wrongAuth {
		t.Fatal("status used wrong URL or credential")
	}
	if len(a.reports) != 1 || a.reports[0].Success || !a.reports[0].ContainerStopped || a.reports[0].JobToken != agentTestJobToken {
		t.Fatalf("invalid stop report: count=%d", len(a.reports))
	}
	if !strings.Contains(a.log, "canceled") || strings.Contains(a.log, "run failed") {
		t.Fatalf("cancellation log=%s", a.log)
	}
	stopped := false
	for _, e := range d.Events() {
		if e.Operation == "stop" {
			stopped = true
			if e.Timeout == nil || *e.Timeout != 30 {
				t.Fatal("wrong grace period")
			}
		}
	}
	if !stopped {
		t.Fatal("container not stopped")
	}
}

// Allow the watcher to perform more than one lookup before a successful exit.
type delayedLogs struct{ *dockerfake.Engine }

func (d delayedLogs) ContainerLogs(ctx context.Context, id string, o container.LogsOptions) (io.ReadCloser, error) {
	r, e := d.Engine.ContainerLogs(ctx, id, o)
	return &slowReader{ReadCloser: r}, e
}

type slowReader struct {
	io.ReadCloser
	once sync.Once
}

func (r *slowReader) Read(p []byte) (int, error) {
	r.once.Do(func() { time.Sleep(3200 * time.Millisecond) })
	return r.ReadCloser.Read(p)
}
func TestExecuteRun_OldAPIKeepsRunning(t *testing.T) {
	for _, tc := range []struct {
		name         string
		code         int
		body         string
		disconnected bool
	}{
		{"404", 404, agentTestJobToken, false}, {"405", 405, agentTestJobToken, false}, {"500", 500, agentTestJobToken, false}, {"unreachable", 200, "", true},
		{"empty", 200, `{"status":""}`, false}, {"malformed", 200, agentTestJobToken, false}, {"oversized", 200, `{"status":"planning","padding":"` + strings.Repeat("x", 5000) + `"}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newAgentAPI(t, tc.code, tc.body)
			a.disconnected = tc.disconnected
			log := captureAgentLog(t)
			d := dockerfake.New(0)
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			executeRun(ctx, a.server.URL, "org", "pool-token", agentRunner(delayedLogs{d}), agentSpec())
			a.mu.Lock()
			defer a.mu.Unlock()
			if len(a.reports) != 1 || !a.reports[0].Success || d.Starts() != 1 {
				t.Fatalf("normal execution failed: reports=%d starts=%d", len(a.reports), d.Starts())
			}
			if a.statusCalls.Load() < 1 {
				t.Fatal("status callback not polled")
			}
			if strings.Count(log.String(), "run status lookup failed") != 1 {
				t.Fatalf("want one warning: %s", log.String())
			}
			if strings.Contains(log.String(), agentTestJobToken) || strings.Contains(a.log, agentTestJobToken) {
				t.Fatal("job token leaked")
			}
		})
	}
}
func TestExecuteRun_EarlierAttemptStillRunning(t *testing.T) {
	a := newAgentAPI(t, 200, `{"status":"planning"}`)
	d := dockerfake.New(0)
	d.Seed("crucible-run-"+agentTestRun[:8]+"-tracked", map[string]string{runner.RunIDLabel: agentTestRun, runner.RunTypeLabel: "tracked"}, true)
	executeRun(context.Background(), a.server.URL, "org", "pool-token", agentRunner(d), agentSpec())
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.log != "" || len(a.reports) != 0 || d.Starts() != 0 {
		t.Fatalf("prior attempt overwritten: log=%q reports=%d starts=%d", a.log, len(a.reports), d.Starts())
	}
}
