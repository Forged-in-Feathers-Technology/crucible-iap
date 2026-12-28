// SPDX-License-Identifier: AGPL-3.0-or-later
package policy

import (
	"slices"

	"github.com/open-policy-agent/opa/v1/ast"
	"github.com/open-policy-agent/opa/v1/rego"
)

// Policy source is tenant input and is compiled inside the API and worker
// processes, so built-ins that reach the network, the file system or the process
// environment are removed. The JSON schema built-ins are included because a
// $ref in a schema is fetched over http or file.
var blockedBuiltins = []string{
	"http.send",
	"json.match_schema",
	"json.verify_schema",
	"net.lookup_ip_addr",
	"opa.runtime",
}

var capabilities = func() *ast.Capabilities {
	caps := ast.CapabilitiesForThisVersion()
	caps.Builtins = slices.DeleteFunc(caps.Builtins, func(b *ast.Builtin) bool {
		return slices.Contains(blockedBuiltins, b.Name)
	})
	caps.AllowNet = []string{} // nil would allow every host
	return caps
}()

// compiler returns the only supported way to build a query from policy source.
func compiler(t Type, filename, source string) *rego.Rego {
	return rego.New(
		rego.Capabilities(capabilities),
		rego.Query(queryForType(t)),
		rego.Module(filename, source),
	)
}
