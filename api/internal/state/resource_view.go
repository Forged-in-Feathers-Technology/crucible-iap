// SPDX-License-Identifier: AGPL-3.0-or-later
package state

import (
	"encoding/json"
	"errors"
)

// This file holds the pure (no HTTP, no database) logic for presenting a
// resource from a Terraform state file: a human-readable display name for the
// resource list, and a redacted JSON view of a single resource.

// redactedValue replaces attribute values that Terraform marked sensitive.
const redactedValue = "(sensitive)"

var errResourceNotFound = errors.New("resource not found in state")

// resourceAddress builds the address shown in the resource list:
// [module.]type.name. It matches what ListResources has always returned.
func resourceAddress(module, rtype, name string) string {
	addr := rtype + "." + name
	if module != "" {
		addr = module + "." + addr
	}
	return addr
}

// displayName picks a human-readable name for a resource from its first
// instance's attributes: the "name" attribute, then the "Name" tag, then "id".
// It returns "" when none of those is a non-empty string.
func displayName(instances []any) string {
	if len(instances) == 0 {
		return ""
	}
	inst, ok := instances[0].(map[string]any)
	if !ok {
		return ""
	}
	attrs, ok := inst["attributes"].(map[string]any)
	if !ok {
		return ""
	}
	if s, ok := attrs["name"].(string); ok && s != "" {
		return s
	}
	if tags, ok := attrs["tags"].(map[string]any); ok {
		if s, ok := tags["Name"].(string); ok && s != "" {
			return s
		}
	}
	if s, ok := attrs["id"].(string); ok && s != "" {
		return s
	}
	return ""
}

// stepKey decodes one step of a Terraform sensitive_attributes path. A get_attr
// step carries the attribute name; an index step carries a map key (string) or a
// list position (number).
func stepKey(step any) (name string, idx int, isIdx, ok bool) {
	m, isMap := step.(map[string]any)
	if !isMap {
		return "", 0, false, false
	}
	switch m["type"] {
	case "get_attr":
		s, isStr := m["value"].(string)
		return s, 0, false, isStr
	case "index":
		v, isMap := m["value"].(map[string]any)
		if !isMap {
			return "", 0, false, false
		}
		switch k := v["value"].(type) {
		case string:
			return k, 0, false, true
		case float64:
			return "", int(k), true, true
		}
	}
	return "", 0, false, false
}

// redactPath replaces the value at path inside root with redactedValue. Paths
// that do not resolve are ignored.
func redactPath(root any, path []any) {
	cur := root
	for i, step := range path {
		name, idx, isIdx, ok := stepKey(step)
		if !ok {
			return
		}
		last := i == len(path)-1
		if isIdx {
			list, isList := cur.([]any)
			if !isList || idx < 0 || idx >= len(list) {
				return
			}
			if last {
				list[idx] = redactedValue
				return
			}
			cur = list[idx]
			continue
		}
		obj, isObj := cur.(map[string]any)
		if !isObj {
			return
		}
		if _, present := obj[name]; !present {
			return
		}
		if last {
			obj[name] = redactedValue
			return
		}
		cur = obj[name]
	}
}

// redactInstance masks every attribute the instance lists in
// sensitive_attributes and drops the provider-private blob. The sensitive path
// list itself is kept so the viewer can see what was masked.
func redactInstance(inst map[string]any) {
	delete(inst, "private")
	paths, _ := inst["sensitive_attributes"].([]any)
	for _, p := range paths {
		if path, ok := p.([]any); ok {
			redactPath(inst["attributes"], path)
		}
	}
}

// findResource returns the resource at address from the raw state JSON, with
// sensitive attributes redacted. mode ("managed" or "data") narrows the match
// when a managed resource and a data source share an address; empty matches
// either. It returns errResourceNotFound when nothing matches.
func findResource(stateJSON []byte, address, mode string) (map[string]any, error) {
	var raw struct {
		Resources []map[string]any `json:"resources"`
	}
	if err := json.Unmarshal(stateJSON, &raw); err != nil {
		return nil, err
	}
	for _, r := range raw.Resources {
		module, _ := r["module"].(string)
		rtype, _ := r["type"].(string)
		name, _ := r["name"].(string)
		rmode, _ := r["mode"].(string)
		if resourceAddress(module, rtype, name) != address {
			continue
		}
		if mode != "" && rmode != mode {
			continue
		}
		if insts, ok := r["instances"].([]any); ok {
			for _, i := range insts {
				if inst, ok := i.(map[string]any); ok {
					redactInstance(inst)
				}
			}
		}
		return r, nil
	}
	return nil, errResourceNotFound
}
