// Package poolid parses the pool user IDs that Passport credentials carry.
package poolid

import "strings"

// Split splits a credential-scoped ID ("principal-c-client") into its
// principal and client parts. An ID without both parts is returned as the
// principal with an empty client.
func Split(identity string) (string, string) {
	if principal, client, ok := strings.Cut(identity, "-c-"); ok && principal != "" && client != "" {
		return principal, client
	}
	return identity, ""
}

// Join builds the credential-scoped ID that Split parses.
func Join(principal, client string) string {
	return principal + "-c-" + client
}
