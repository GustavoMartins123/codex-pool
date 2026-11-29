package credstore

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

func TestPersistJSONReportsTheBytesOnDisk(t *testing.T) {
	path := filepath.Join(t.TempDir(), "account.json")
	var gotPath string
	var gotBytes []byte
	vault := keyedTestVault(t, hexKey(t, 1, 'a'), nil)
	vault.OnPersist = func(path string, atRest []byte) { gotPath, gotBytes = path, atRest }

	if err := vault.PersistJSON(path, map[string]any{"api_key": "persisted"}); err != nil {
		t.Fatal(err)
	}
	onDisk, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if gotPath != path || !bytes.Equal(gotBytes, onDisk) {
		t.Fatalf("OnPersist got (%q, %d bytes), file has %d bytes", gotPath, len(gotBytes), len(onDisk))
	}
	if !IsEncrypted(onDisk) {
		t.Fatal("persisted file is not encrypted")
	}
}

func TestPersistJSONSkipsTheCallbackWhenItCannotEncode(t *testing.T) {
	called := false
	vault := Vault{OnPersist: func(string, []byte) { called = true }}
	if err := vault.PersistJSON(filepath.Join(t.TempDir(), "account.json"), map[string]any{}); err == nil {
		t.Fatal("write without a store succeeded")
	}
	if called {
		t.Fatal("OnPersist ran without encoded bytes")
	}
}

func TestWritesWithoutPersistDoNotReport(t *testing.T) {
	called := false
	vault := keyedTestVault(t, hexKey(t, 1, 'a'), nil)
	vault.OnPersist = func(string, []byte) { called = true }
	dir := t.TempDir()
	if err := vault.AtomicWriteJSON(filepath.Join(dir, "a.json"), map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if err := vault.WriteAccountFile(filepath.Join(dir, "b.json"), []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	if called {
		t.Fatal("a plain write reported a persist")
	}
}
