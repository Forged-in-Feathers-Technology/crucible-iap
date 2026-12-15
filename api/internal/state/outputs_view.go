// SPDX-License-Identifier: AGPL-3.0-or-later
package state

import (
	"encoding/json"
	"sort"
)

// StateOutput is one root-module output from the Terraform state.
type StateOutput struct {
	Name      string          `json:"name"`
	Type      json.RawMessage `json:"type"`
	Value     any             `json:"value"`
	Sensitive bool            `json:"sensitive"`
}

// extractOutputs returns the state's root outputs sorted by name. The value of
// an output Terraform marked sensitive is replaced with redactedValue; the real
// value never leaves this function.
func extractOutputs(stateJSON []byte) ([]StateOutput, error) {
	var st struct {
		Outputs map[string]struct {
			Value     any             `json:"value"`
			Type      json.RawMessage `json:"type"`
			Sensitive bool            `json:"sensitive"`
		} `json:"outputs"`
	}
	if err := json.Unmarshal(stateJSON, &st); err != nil {
		return nil, err
	}
	out := make([]StateOutput, 0, len(st.Outputs))
	for name, o := range st.Outputs {
		v := o.Value
		if o.Sensitive {
			v = redactedValue
		}
		out = append(out, StateOutput{Name: name, Type: o.Type, Value: v, Sensitive: o.Sensitive})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}
