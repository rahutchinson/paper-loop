package flows

import "strings"

// CleanName makes a visible document name safe as a file name: path
// separators and control characters become spaces, runs collapse, and it is
// capped at 120 bytes.
func CleanName(s string) string {
	s = strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' || r == ':' || r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	s = strings.Trim(s, ". ")
	if len(s) > 120 {
		s = strings.TrimSpace(truncateUTF8(s, 120))
	}
	if s == "" {
		s = "Untitled"
	}
	return s
}

func truncateUTF8(s string, n int) string {
	for n > 0 && n < len(s) && (s[n]&0xC0) == 0x80 {
		n--
	}
	return s[:n]
}
