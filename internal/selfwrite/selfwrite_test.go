package selfwrite

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRegistryMatchesOnlyItsOwnBytes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "one.json")
	if err := os.WriteFile(path, []byte("persisted"), 0o600); err != nil {
		t.Fatal(err)
	}
	files := New()
	if files.Matches(path) {
		t.Fatal("unknown file matched")
	}
	files.Note(path, []byte("persisted"))
	if !files.Matches(path) {
		t.Fatal("persisted bytes did not match")
	}
	if err := os.WriteFile(path, []byte("edited elsewhere"), 0o600); err != nil {
		t.Fatal(err)
	}
	if files.Matches(path) {
		t.Fatal("an outside edit matched the persisted bytes")
	}
	var none *Registry
	if none.Matches(path) {
		t.Fatal("nil registry matched")
	}
}
