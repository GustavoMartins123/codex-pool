package claudecode

import "testing"

func TestModelSupportsEffort(t *testing.T) {
	for model, want := range map[string]bool{
		"claude-haiku-5-5":           true,
		"claude-opus-5-5":            true,
		"claude-sonnet-5-5":          true,
		"claude-fable-5-2":           true,
		"claude-opus-4-8":            true,
		"claude-haiku-4-5-20251001":  false,
		"claude-sonnet-4-5-20250929": false,
	} {
		if got := ModelSupportsEffort(model); got != want {
			t.Errorf("ModelSupportsEffort(%q) = %v, want %v", model, got, want)
		}
	}
}
