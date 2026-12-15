// SPDX-License-Identifier: AGPL-3.0-or-later
package webhooks

import (
	"net/http/httptest"
	"testing"

	"github.com/labstack/echo/v4"
)

func TestRunnerAPIURL(t *testing.T) {
	newCtx := func() echo.Context {
		req := httptest.NewRequest("POST", "/api/v1/webhooks/s1", nil)
		req.Host = "crucible-hooks.example.com"
		return echo.New().NewContext(req, httptest.NewRecorder())
	}

	t.Run("RUNNER_API_URL wins over the request host", func(t *testing.T) {
		t.Setenv("RUNNER_API_URL", "http://crucible-api:8080")
		if got := runnerAPIURL(newCtx()); got != "http://crucible-api:8080" {
			t.Fatalf("got %q", got)
		}
	})

	t.Run("falls back to the request host when unset", func(t *testing.T) {
		t.Setenv("RUNNER_API_URL", "")
		if got := runnerAPIURL(newCtx()); got != "http://crucible-hooks.example.com" {
			t.Fatalf("got %q", got)
		}
	})
}
