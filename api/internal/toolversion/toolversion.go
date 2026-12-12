// SPDX-License-Identifier: AGPL-3.0-or-later

// Package toolversion validates the IaC tool version string of a stack
// (tool_version). The value is interpolated into download URLs and file paths
// by the runner entrypoint, so it must be a plain MAJOR.MINOR.PATCH version
// with an optional pre-release suffix. The same pattern lives in
// runner/entrypoint.sh (TOOL_VERSION_RE) and runner/tests/tool_version_test.sh
// keeps the two identical.
package toolversion

import (
	"errors"
	"regexp"
)

// Pattern is the accepted version syntax (ERE, valid in Go RE2 and bash).
const Pattern = `^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z]+(\.[0-9A-Za-z]+)*)?$`

// MaxLen is the longest accepted value in bytes.
const MaxLen = 64

// ErrInvalid is returned for any value that is not empty and not a valid version.
var ErrInvalid = errors.New("tool_version: must be MAJOR.MINOR.PATCH with an optional pre-release suffix such as 1.9.0 or 1.10.0-rc1, without a leading v")

var re = regexp.MustCompile(Pattern)

// Validate returns nil for "" (meaning the version baked into the runner image)
// and for a version matching Pattern. It never trims or normalises the value.
func Validate(v string) error {
	if v == "" {
		return nil
	}
	if len(v) > MaxLen || !re.MatchString(v) {
		return ErrInvalid
	}
	return nil
}
