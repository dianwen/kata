package apitypes

import "regexp"

var nameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

// ValidName reports whether s is a legal environment or instance name:
// lowercase alphanumerics and hyphens, starting with an alphanumeric,
// at most 32 characters.
func ValidName(s string) bool {
	return nameRe.MatchString(s)
}
