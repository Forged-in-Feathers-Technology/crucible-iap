// SPDX-License-Identifier: AGPL-3.0-or-later
package export

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/ponack/crucible-iap/internal/toolversion"
)

func TestValidateManifest_AllValid(t *testing.T) {
	m := Manifest{
		Stacks:     []ExportedStack{{Name: "a", ToolVersion: "1.9.0"}, {Name: "b", ToolVersion: "1.10.0-rc1"}},
		Templates:  []ExportedTemplate{{Name: "t", ToolVersion: "1.9.0"}},
		Blueprints: []ExportedBlueprint{{Name: "bp", ToolVersion: "1.9.0"}},
	}
	if err := validateManifest(m); err != nil {
		t.Fatalf("want nil, got %v", err)
	}
}

func TestValidateManifest_EmptyValuesValid(t *testing.T) {
	m := Manifest{
		Stacks:     []ExportedStack{{Name: "a"}},
		Templates:  []ExportedTemplate{{Name: "t"}},
		Blueprints: []ExportedBlueprint{{Name: "bp"}},
	}
	if err := validateManifest(m); err != nil {
		t.Fatalf("want nil, got %v", err)
	}
}

func TestValidateManifest_InvalidItemNamed(t *testing.T) {
	cases := []struct {
		name string
		m    Manifest
		want string
	}{
		{"stack", Manifest{Stacks: []ExportedStack{{Name: "ok", ToolVersion: "1.9.0"}, {Name: "bad", ToolVersion: "latest"}}}, `stacks[1] "bad"`},
		{"template", Manifest{Templates: []ExportedTemplate{{Name: "tpl", ToolVersion: "v1.9.0"}}}, `stack_templates[0] "tpl"`},
		{"blueprint", Manifest{Blueprints: []ExportedBlueprint{{Name: "bp", ToolVersion: "1.9.0;id"}}}, `blueprints[0] "bp"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateManifest(tc.m)
			if err == nil || !strings.Contains(err.Error(), tc.want) || !errors.Is(err, toolversion.ErrInvalid) {
				t.Fatalf("want error containing %q wrapping ErrInvalid, got %v", tc.want, err)
			}
		})
	}
}

// A nil pool panics on any DB use, so a clean 400 proves validation ran before
// the first write (the worker pool in the manifest comes first in import order).
func TestImport_InvalidToolVersionRejectedBeforeWrites(t *testing.T) {
	body := `{"version":"` + manifestVersion + `",
		"worker_pools":[{"name":"pool-1"}],
		"stacks":[{"name":"bad-stack","tool":"opentofu","tool_version":"latest","repo_url":"https://example.com/r.git"}]}`
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
	c := echo.New().NewContext(req, httptest.NewRecorder())
	c.Set("orgID", "00000000-0000-0000-0000-000000000001")
	c.Set("userID", "00000000-0000-0000-0000-000000000002")

	h := &Handler{}
	err := h.Import(c)
	var he *echo.HTTPError
	if !errors.As(err, &he) || he.Code != http.StatusBadRequest {
		t.Fatalf("want 400 HTTPError, got %v", err)
	}
	if msg, _ := he.Message.(string); !strings.Contains(msg, `stacks[0] "bad-stack"`) {
		t.Fatalf("message does not name the item: %v", he.Message)
	}
}
