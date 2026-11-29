package secrethash

import "testing"

func TestSecureSecretEquals(t *testing.T) {
	cases := []struct {
		name string
		a    string
		b    string
		want bool
	}{
		{"equal secrets", "correct-horse-battery-staple", "correct-horse-battery-staple", true},
		{"same length different value", "correct-horse-battery-staple", "wrong-horse-battery-staple", false},
		{"different lengths", "short", "a-much-longer-secret-value", false},
		{"both empty", "", "", true},
		{"one empty", "", "secret", false},
		{"common prefix", "secret-prefix-a", "secret-prefix-b", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := Equal(tc.a, tc.b); got != tc.want {
				t.Fatalf("Equal(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
			}
		})
	}
}
