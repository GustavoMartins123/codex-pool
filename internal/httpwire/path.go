package httpwire

import "strings"

// NormalizePath trims surrounding space and trailing slashes from a request
// path. An empty path becomes "/".
func NormalizePath(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return "/"
	}
	// Reverse proxies and clients sometimes leave a trailing slash.
	if path != "/" {
		path = strings.TrimRight(path, "/")
	}
	return path
}
