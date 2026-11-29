package logredact

import "strings"

// SafeText renders a body for a single log line: newlines are escaped and
// secrets are redacted.
func SafeText(b []byte) string {
	s := string(b)
	s = strings.ReplaceAll(s, "\n", "\\n")
	s = strings.ReplaceAll(s, "\r", "\\r")
	return Redact(s)
}
