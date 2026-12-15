// SPDX-License-Identifier: AGPL-3.0-or-later
package state

import (
	"encoding/json"
	"errors"
	"reflect"
	"testing"
)

// mustJSON decodes a JSON literal into the generic shape encoding/json produces
// for state files.
func mustJSON(t *testing.T, s string) any {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		t.Fatalf("bad test JSON: %v", err)
	}
	return v
}

func TestDisplayName(t *testing.T) {
	cases := []struct {
		name string
		inst string
		want string
	}{
		{"name attribute wins", `[{"attributes":{"name":"logs","id":"i-1","tags":{"Name":"t"}}}]`, "logs"},
		{"Name tag when no name", `[{"attributes":{"id":"i-1","tags":{"Name":"web-1"}}}]`, "web-1"},
		{"id when no name or tag", `[{"attributes":{"id":"i-0abc"}}]`, "i-0abc"},
		{"empty name falls through", `[{"attributes":{"name":"","id":"i-9"}}]`, "i-9"},
		{"non-string name ignored", `[{"attributes":{"name":42,"id":"i-9"}}]`, "i-9"},
		{"nothing usable", `[{"attributes":{"count":3}}]`, ""},
		{"no instances", `[]`, ""},
		{"attributes not an object", `[{"attributes":null}]`, ""},
		{"first instance only", `[{"attributes":{"id":"a"}},{"attributes":{"id":"b"}}]`, "a"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			insts, _ := mustJSON(t, tc.inst).([]any)
			if got := displayName(insts); got != tc.want {
				t.Fatalf("displayName = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestRedactInstance(t *testing.T) {
	inst := mustJSON(t, `{
		"schema_version": 1,
		"private": "c2VjcmV0LWJsb2I=",
		"attributes": {
			"id": "db-1",
			"password": "hunter2",
			"endpoint": "db.example.com",
			"settings": {"token": "abc", "region": "us-east-2"},
			"users": [{"pw": "p0", "name": "root"}, {"pw": "p1", "name": "app"}],
			"labels": {"owner": "me", "key": "k1"},
			"list": ["keep", "drop"]
		},
		"sensitive_attributes": [
			[{"type":"get_attr","value":"password"}],
			[{"type":"get_attr","value":"settings"},{"type":"get_attr","value":"token"}],
			[{"type":"get_attr","value":"users"},{"type":"index","value":{"value":1,"type":"number"}},{"type":"get_attr","value":"pw"}],
			[{"type":"get_attr","value":"labels"},{"type":"index","value":{"value":"key","type":"string"}}],
			[{"type":"get_attr","value":"list"},{"type":"index","value":{"value":1,"type":"number"}}],
			[{"type":"get_attr","value":"missing"}],
			[{"type":"get_attr","value":"users"},{"type":"index","value":{"value":9,"type":"number"}}]
		]
	}`).(map[string]any)

	redactInstance(inst)

	if _, ok := inst["private"]; ok {
		t.Fatal("private blob must be dropped")
	}
	want := mustJSON(t, `{
		"id": "db-1",
		"password": "(sensitive)",
		"endpoint": "db.example.com",
		"settings": {"token": "(sensitive)", "region": "us-east-2"},
		"users": [{"pw": "p0", "name": "root"}, {"pw": "(sensitive)", "name": "app"}],
		"labels": {"owner": "me", "key": "(sensitive)"},
		"list": ["keep", "(sensitive)"]
	}`)
	if !reflect.DeepEqual(inst["attributes"], want) {
		got, _ := json.MarshalIndent(inst["attributes"], "", "  ")
		t.Fatalf("attributes after redaction:\n%s", got)
	}
	if _, ok := inst["sensitive_attributes"]; !ok {
		t.Fatal("sensitive_attributes paths should be kept")
	}
}

func TestRedactInstance_MalformedInputDoesNotPanic(t *testing.T) {
	for _, s := range []string{
		`{}`,
		`{"attributes": "text", "sensitive_attributes": [[{"type":"get_attr","value":"x"}]]}`,
		`{"attributes": {"a": 1}, "sensitive_attributes": "nope"}`,
		`{"attributes": {"a": 1}, "sensitive_attributes": [["not a step"], [], [{"type":"weird"}], [{"type":"index","value":"bad"}]]}`,
		`{"attributes": {"a": [1]}, "sensitive_attributes": [[{"type":"get_attr","value":"a"},{"type":"get_attr","value":"b"}]]}`,
	} {
		inst := mustJSON(t, s).(map[string]any)
		redactInstance(inst) // must not panic
	}
}

const sampleState = `{
	"version": 4,
	"resources": [
		{"mode":"managed","type":"aws_s3_bucket","name":"logs","provider":"provider[\"registry.terraform.io/hashicorp/aws\"]",
		 "instances":[{"attributes":{"id":"my-logs","bucket":"my-logs"},"sensitive_attributes":[],"private":"x"}]},
		{"mode":"data","type":"aws_s3_bucket","name":"logs",
		 "instances":[{"attributes":{"id":"data-id"}}]},
		{"module":"module.db","mode":"managed","type":"aws_db_instance","name":"main",
		 "instances":[{"attributes":{"id":"db-1","password":"pw"},
		   "sensitive_attributes":[[{"type":"get_attr","value":"password"}]]}]}
	]
}`

func TestFindResource(t *testing.T) {
	t.Run("plain address", func(t *testing.T) {
		r, err := findResource([]byte(sampleState), "aws_s3_bucket.logs", "managed")
		if err != nil {
			t.Fatal(err)
		}
		if r["mode"] != "managed" {
			t.Fatalf("mode = %v, want managed", r["mode"])
		}
		inst := r["instances"].([]any)[0].(map[string]any)
		if _, ok := inst["private"]; ok {
			t.Fatal("private blob must be dropped")
		}
	})

	t.Run("mode picks the data source", func(t *testing.T) {
		r, err := findResource([]byte(sampleState), "aws_s3_bucket.logs", "data")
		if err != nil {
			t.Fatal(err)
		}
		if r["mode"] != "data" {
			t.Fatalf("mode = %v, want data", r["mode"])
		}
	})

	t.Run("empty mode returns the first match", func(t *testing.T) {
		r, err := findResource([]byte(sampleState), "aws_s3_bucket.logs", "")
		if err != nil || r["mode"] != "managed" {
			t.Fatalf("got %v, %v", r["mode"], err)
		}
	})

	t.Run("module address and sensitive redaction", func(t *testing.T) {
		r, err := findResource([]byte(sampleState), "module.db.aws_db_instance.main", "")
		if err != nil {
			t.Fatal(err)
		}
		attrs := r["instances"].([]any)[0].(map[string]any)["attributes"].(map[string]any)
		if attrs["password"] != redactedValue {
			t.Fatalf("password = %v, want redacted", attrs["password"])
		}
		if attrs["id"] != "db-1" {
			t.Fatalf("id = %v, want db-1", attrs["id"])
		}
	})

	t.Run("not found", func(t *testing.T) {
		_, err := findResource([]byte(sampleState), "aws_s3_bucket.nope", "")
		if !errors.Is(err, errResourceNotFound) {
			t.Fatalf("err = %v, want errResourceNotFound", err)
		}
	})

	t.Run("mode mismatch is not found", func(t *testing.T) {
		_, err := findResource([]byte(sampleState), "aws_db_instance.main", "data")
		if !errors.Is(err, errResourceNotFound) {
			t.Fatalf("err = %v, want errResourceNotFound", err)
		}
	})

	t.Run("invalid JSON", func(t *testing.T) {
		_, err := findResource([]byte(`{not json`), "a.b", "")
		if err == nil || errors.Is(err, errResourceNotFound) {
			t.Fatalf("err = %v, want a parse error", err)
		}
	})
}
