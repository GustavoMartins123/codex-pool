package httpwire

import "strings"

// NormalizePath trims surrounding space and trailing slashes from a request
// path. An empty path, or one made only of slashes, becomes "/".
func NormalizePath(path string) string {
	// Reverse proxies and clients sometimes leave a trailing slash.
	path = strings.TrimRight(strings.TrimSpace(path), "/")
	if path == "" {
		return "/"
	}
	return path
}
