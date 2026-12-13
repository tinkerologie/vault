package format

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestTruncate(t *testing.T) {
	t.Parallel()
	cases := []struct {
		s, suffix string
		n         int
		want      string
	}{
		{"short", "…", 10, "short"},
		{"exactly10!", "…", 10, "exactly10!"},
		{"abcdefghijk", "", 5, "abcde"},
		{"abcdefghijk", "…", 5, "ab…"},
		{"aé", "", 2, "a"},
		{strings.Repeat("é", 10), "…", 9, "ééé…"}, {strings.Repeat("é", 10), "…", 8, "éé…"},
		{"abcdef", "…", 2, ""},
		{"abcdef", "", 0, ""},
		{"abcdef", "", -1, ""},
	}
	for _, c := range cases {
		got := Truncate(c.s, c.n, c.suffix)
		if got != c.want {
			t.Errorf("Truncate(%q, %d, %q) = %q, want %q", c.s, c.n, c.suffix, got, c.want)
		}
		if c.n >= 0 && len(got) > c.n || !utf8.ValidString(got) {
			t.Errorf("Truncate(%q, %d, %q) = %q: too long or invalid UTF-8", c.s, c.n, c.suffix, got)
		}
	}
}
