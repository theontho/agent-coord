package prcoord

// POSIX shell quoting for commands sent over SSH.

import (
	"regexp"
	"strings"
)

var shlexUnsafe = regexp.MustCompile(`[^\w@%+=:,./-]`)

// ShlexQuote quotes s for a POSIX shell.
func ShlexQuote(s string) string {
	if s == "" {
		return "''"
	}
	if !shlexUnsafe.MatchString(s) && isASCII(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] > 0x7f {
			return false
		}
	}
	return true
}

// ShlexJoin quotes and joins argv for a POSIX shell.
func ShlexJoin(argv []string) string {
	parts := make([]string, len(argv))
	for i, a := range argv {
		parts[i] = ShlexQuote(a)
	}
	return strings.Join(parts, " ")
}
