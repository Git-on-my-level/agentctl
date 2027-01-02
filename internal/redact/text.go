// Package redact normalizes diagnostic strings before rendering.
package redact

import "regexp"

var field = regexp.MustCompile(`(?i)(^|[^a-z0-9_])(?:gh[opsur]_|github_pat_|glpat-|gldt-|glrt-|sk-|rk_live_|sk_live_|xox[abpr]-|hf_|npm_|pypi-|ya29\.|AKIA|AIza|-----BEGIN|(?:password|token|secret)\s*=\s*|authorization:\s*(?:(?:bearer|basic)\s+)?)\S*`)

// Text preserves the delimiter so paths and ordinary words like task-list
// remain readable. Match before splitting fields to retain header context.
func Text(s string) string {
	return field.ReplaceAllString(s, "${1}[redacted]")
}
