package forms

import (
	"regexp"
	"strings"
)

var emailPattern = regexp.MustCompile(`^[^\s@]+@[^\s@]+\.[^\s@]+$`)

// normalizeText trims surrounding whitespace and truncates to at most max runes.
func normalizeText(v string, max int) string {
	v = strings.TrimSpace(v)
	r := []rune(v)
	if len(r) > max {
		v = string(r[:max])
	}
	return v
}

func isValidEmail(email string) bool {
	return emailPattern.MatchString(email)
}
