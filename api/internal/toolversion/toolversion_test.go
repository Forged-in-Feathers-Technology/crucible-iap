// SPDX-License-Identifier: AGPL-3.0-or-later
package toolversion

import (
	"errors"
	"strings"
	"testing"
)

func TestValidate_Valid(t *testing.T) {
	for _, v := range []string{
		"", "1.9.0", "1.10.0-rc1", "0.72.1", "1.11.0-beta2",
		"1.6.0-alpha20240101", "1.6.0-rc.1",
		"1.9.0-" + strings.Repeat("a", 64-len("1.9.0-")),
	} {
		t.Run(v, func(t *testing.T) {
			if err := Validate(v); err != nil {
				t.Fatalf("Validate(%q) = %v, want nil", v, err)
			}
		})
	}
	if got := len("1.9.0-" + strings.Repeat("a", 64-len("1.9.0-"))); got != MaxLen {
		t.Fatalf("boundary fixture is %d bytes, want %d", got, MaxLen)
	}
}

func TestValidate_Invalid(t *testing.T) {
	for _, v := range []string{
		"v1.9.0", "latest", "1.9", "1.9.0+b1", "~>1.9", ">=1.9.0",
		"1.9.0-", "1.9.0-rc..1", "1.9.0\n", " 1.9.0", "1.9.0 ", "   ",
		"1.9.0 ; id", "1.9.0$(id)", "1.9.0\x00", "１.９.０",
		"1.9.0-" + strings.Repeat("a", 65-len("1.9.0-")),
	} {
		t.Run(strings.ToValidUTF8(v, "?"), func(t *testing.T) {
			if err := Validate(v); !errors.Is(err, ErrInvalid) {
				t.Fatalf("Validate(%q) = %v, want ErrInvalid", v, err)
			}
		})
	}
}
