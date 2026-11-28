package poolid

import "testing"

func TestSplit(t *testing.T) {
	for _, tc := range []struct {
		in, principal, client string
	}{
		{"alice-c-laptop", "alice", "laptop"},
		{"alice", "alice", ""},
		{"-c-laptop", "-c-laptop", ""},
		{"alice-c-", "alice-c-", ""},
		{"alice-c-laptop-c-two", "alice", "laptop-c-two"},
		{"", "", ""},
	} {
		principal, client := Split(tc.in)
		if principal != tc.principal || client != tc.client {
			t.Fatalf("Split(%q) = (%q, %q), want (%q, %q)", tc.in, principal, client, tc.principal, tc.client)
		}
	}
}
