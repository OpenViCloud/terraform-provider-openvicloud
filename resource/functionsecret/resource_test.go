package functionsecret

import (
	"strings"
	"testing"
)

// The API counts the value in bytes of UTF-8, 1 to 4096.
func TestCheckValue_CountsBytes_NotCharacters(t *testing.T) {
	cases := []struct {
		name  string
		value string
		ok    bool
	}{
		{"one byte", "a", true},
		{"4096 bytes", strings.Repeat("a", 4096), true},
		{"4096 bytes in 3-byte characters", strings.Repeat("a", 4093) + "ả", true},
		{"empty", "", false},
		{"4097 bytes", strings.Repeat("a", 4097), false},
		{"1366 characters of 3 bytes: 4098 bytes", strings.Repeat("ả", 1366), false},
	}
	for _, c := range cases {
		if got := CheckValue(c.value) == ""; got != c.ok {
			t.Errorf("%s: accepted = %v, want %v (%d bytes)", c.name, got, c.ok, len(c.value))
		}
	}
}
