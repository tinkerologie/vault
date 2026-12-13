package format

import "unicode/utf8"

// Truncate caps s at n bytes without splitting a UTF-8 character. When it
// cuts, it appends suffix (such as "…") inside the n bytes; a suffix that
// does not fit leaves nothing. Stored text, log lines and provider message
// limits are counted in bytes, so this is the one place that cuts them.
func Truncate(s string, n int, suffix string) string {
	if len(s) <= n {
		return s
	}
	cut := n - len(suffix)
	if cut < 0 {
		return ""
	}
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + suffix
}
