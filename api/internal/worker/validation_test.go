// SPDX-License-Identifier: AGPL-3.0-or-later
package worker

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/ponack/crucible-iap/internal/statebackend"
)

type fakeStateReader struct {
	data []byte
	err  error
}

func (f fakeStateReader) Read(context.Context, string) ([]byte, error) { return f.data, f.err }

func TestStateStatusForError(t *testing.T) {
	missing := &statebackend.MissingStateError{Versions: 2, LastSerial: 9, LastAt: time.Unix(0, 0)}
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"missing", missing, "state_missing"},
		{"wrapped missing", fmt.Errorf("read state: %w", missing), "state_missing"},
		{"no state at all", errNoState, "unknown"},
		{"other error", errors.New("backend unreachable"), "unknown"},
		{"parse error", fmt.Errorf("parse state: %w", errors.New("bad json")), "unknown"},
	}
	for _, tc := range cases {
		if got := stateStatusForError(tc.err); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestFetchStateInput_MissingKeepsSentinel(t *testing.T) {
	missing := &statebackend.MissingStateError{Versions: 1, LastSerial: 3, LastAt: time.Unix(0, 0)}
	w := &ValidationWorker{reader: fakeStateReader{err: missing}}
	_, err := w.fetchStateInput(context.Background(), "s1")
	if !errors.Is(err, statebackend.ErrStateMissing) {
		t.Fatalf("want error matching ErrStateMissing, got %v", err)
	}
	if got := stateStatusForError(err); got != "state_missing" {
		t.Fatalf("status %q, want state_missing", got)
	}
}

func TestFetchStateInput_NilDataIsUnknown(t *testing.T) {
	w := &ValidationWorker{reader: fakeStateReader{}}
	_, err := w.fetchStateInput(context.Background(), "s1")
	if err == nil {
		t.Fatal("want an error when there is no state to validate")
	}
	if errors.Is(err, statebackend.ErrStateMissing) {
		t.Fatalf("new stack must not look like missing state: %v", err)
	}
	if got := stateStatusForError(err); got != "unknown" {
		t.Fatalf("status %q, want unknown", got)
	}
}

func TestFetchStateInput_ValidJSON(t *testing.T) {
	w := &ValidationWorker{reader: fakeStateReader{data: []byte(`{"serial":4,"resources":[]}`)}}
	got, err := w.fetchStateInput(context.Background(), "s1")
	if err != nil {
		t.Fatal(err)
	}
	if got["serial"] != float64(4) {
		t.Fatalf("unexpected state %v", got)
	}
}

func TestFetchStateInput_InvalidJSON(t *testing.T) {
	w := &ValidationWorker{reader: fakeStateReader{data: []byte(`{not json`)}}
	_, err := w.fetchStateInput(context.Background(), "s1")
	if err == nil {
		t.Fatal("want a parse error")
	}
	if got := stateStatusForError(err); got != "unknown" {
		t.Fatalf("status %q, want unknown", got)
	}
}
