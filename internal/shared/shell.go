package shared

import "strings"

// ShellQuote returns value as one literal POSIX shell word.
func ShellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}
