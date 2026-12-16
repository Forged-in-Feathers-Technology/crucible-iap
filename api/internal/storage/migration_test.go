// SPDX-License-Identifier: AGPL-3.0-or-later
package storage

import (
	"strings"
	"testing"
)

func TestVerifyCopiedObject(t *testing.T) {
	tests := []struct {
		name        string
		sourceBytes int64
		sourceHash  []byte
		targetBytes int64
		targetHash  []byte
		wantError   string
	}{
		{name: "matching object", sourceBytes: 12, sourceHash: []byte("same"), targetBytes: 12, targetHash: []byte("same")},
		{name: "corrupt object", sourceBytes: 12, sourceHash: []byte("source"), targetBytes: 12, targetHash: []byte("corrupt"), wantError: "SHA-256 mismatch"},
		{name: "truncated object", sourceBytes: 12, sourceHash: []byte("same"), targetBytes: 11, targetHash: []byte("same"), wantError: "target size mismatch"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := verifyCopiedObject(tt.sourceBytes, tt.sourceHash, tt.targetBytes, tt.targetHash)
			if tt.wantError == "" && err != nil {
				t.Fatalf("verifyCopiedObject() error = %v", err)
			}
			if tt.wantError != "" && (err == nil || !strings.Contains(err.Error(), tt.wantError)) {
				t.Fatalf("verifyCopiedObject() error = %v, want containing %q", err, tt.wantError)
			}
		})
	}
}

func TestCompareObjectInventory(t *testing.T) {
	set := func(keys ...string) map[string]struct{} {
		result := make(map[string]struct{}, len(keys))
		for _, key := range keys {
			result[key] = struct{}{}
		}
		return result
	}
	tests := []struct {
		name      string
		expected  map[string]struct{}
		seen      map[string]struct{}
		wantError string
	}{
		{name: "same keys", expected: set("state.json", "plans/1.bin"), seen: set("plans/1.bin", "state.json")},
		{name: "missing key", expected: set("state.json", "plans/1.bin"), seen: set("state.json"), wantError: "missing object"},
		{name: "extra key", expected: set("state.json"), seen: set("state.json", "unexpected.txt"), wantError: "unexpected target object"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := compareObjectInventory(tt.expected, tt.seen)
			if tt.wantError == "" && err != nil {
				t.Fatalf("compareObjectInventory() error = %v", err)
			}
			if tt.wantError != "" && (err == nil || !strings.Contains(err.Error(), tt.wantError)) {
				t.Fatalf("compareObjectInventory() error = %v, want containing %q", err, tt.wantError)
			}
		})
	}
}
