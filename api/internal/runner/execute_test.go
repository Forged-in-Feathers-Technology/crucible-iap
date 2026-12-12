// SPDX-License-Identifier: AGPL-3.0-or-later
package runner

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/ponack/crucible-iap/internal/toolversion"
)

func TestExecute_InvalidToolVersion(t *testing.T) {
	spec := fullSpec("opentofu")
	spec.ToolVersion = "1.9.0\n; id"
	var log bytes.Buffer
	err := (&Runner{}).Execute(context.Background(), spec, &log)
	if !errors.Is(err, toolversion.ErrInvalid) {
		t.Fatalf("want ErrInvalid, got %v", err)
	}
	out := log.String()
	if n := strings.Count(out, "\n"); n != 1 {
		t.Fatalf("want exactly one log line, got %d: %q", n, out)
	}
	if !strings.Contains(out, `invalid tool_version "1.9.0\n; id"`) {
		t.Fatalf("log lacks the escaped value: %q", out)
	}
}

func TestExecute_InvalidToolVersionNeverTouchesDocker(t *testing.T) {
	spec := fullSpec("opentofu")
	spec.ToolVersion = "latest"
	var log bytes.Buffer
	// A zero Runner has no Docker client: any attempt to prepare the image or
	// start a container would panic.
	err := (&Runner{}).Execute(context.Background(), spec, &log)
	if !errors.Is(err, toolversion.ErrInvalid) {
		t.Fatalf("want ErrInvalid, got %v", err)
	}
}
