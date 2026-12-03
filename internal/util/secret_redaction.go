package util

import "regexp"

var (
	bareCredentialPattern = regexp.MustCompile(`\b(?:ya29\.[A-Za-z0-9._-]+|1//[A-Za-z0-9._-]+|sk-[A-Za-z0-9._-]{16,})`)
	appealTokenPattern    = regexp.MustCompile(
		`(?i)(^|[?&\s"'(=,:;\[]|\\u0026|\\u003f)plt=(?:\[redacted]|[^\s&"'<>\\,;)}\]]+)`,
	)
)

// RedactCredentialSecrets masks credentials echoed in diagnostic messages.
func RedactCredentialSecrets(message string) string {
	message = appealTokenPattern.ReplaceAllString(message, `${1}plt=[REDACTED]`)
	return bareCredentialPattern.ReplaceAllString(message, "[REDACTED]")
}
