// SPDX-License-Identifier: AGPL-3.0-or-later
package state

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestExtractOutputs(t *testing.T) {
	const st = `{"version":4,"outputs":{
	  "zeta":{"value":"z","type":"string"},
	  "bucket_arn":{"value":"arn:aws:s3:::b","type":"string","sensitive":false},
	  "db_password":{"value":"hunter2","type":"string","sensitive":true},
	  "ids":{"value":["a","b"],"type":["list","string"]},
	  "cfg":{"value":{"n":1},"type":["object",{"n":"number"}]}
	},"resources":[]}`
	got, err := extractOutputs([]byte(st))
	if err != nil {
		t.Fatal(err)
	}
	names := make([]string, len(got))
	for i, o := range got {
		names[i] = o.Name
	}
	if strings.Join(names, ",") != "bucket_arn,cfg,db_password,ids,zeta" {
		t.Fatalf("order = %v", names)
	}
	byName := map[string]StateOutput{}
	for _, o := range got {
		byName[o.Name] = o
	}
	if byName["db_password"].Value != redactedValue || !byName["db_password"].Sensitive {
		t.Fatalf("sensitive output not redacted: %+v", byName["db_password"])
	}
	blob, _ := json.Marshal(got)
	if strings.Contains(string(blob), "hunter2") {
		t.Fatalf("sensitive value leaked in JSON: %s", blob)
	}
	if byName["bucket_arn"].Value != "arn:aws:s3:::b" || byName["bucket_arn"].Sensitive {
		t.Fatalf("plain output wrong: %+v", byName["bucket_arn"])
	}
	if string(byName["ids"].Type) != `["list","string"]` {
		t.Fatalf("type = %s", byName["ids"].Type)
	}
	if m, ok := byName["cfg"].Value.(map[string]any); !ok || m["n"] != float64(1) {
		t.Fatalf("object value = %#v", byName["cfg"].Value)
	}
}

func TestExtractOutputs_NoneAndInvalid(t *testing.T) {
	for _, in := range []string{`{}`, `{"outputs":{}}`, `{"outputs":null}`} {
		got, err := extractOutputs([]byte(in))
		if err != nil || got == nil || len(got) != 0 {
			t.Fatalf("%s: got %#v, %v; want empty non-nil slice", in, got, err)
		}
	}
	if _, err := extractOutputs([]byte(`{`)); err == nil {
		t.Fatal("invalid JSON should error")
	}
}
