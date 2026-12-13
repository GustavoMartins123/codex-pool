package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.etcd.io/bbolt"
)

const v1PassportSecret = "old-development-passport-key-with-letters"

var v2PassportSecret = "v2:" + testPassportV2Material

func passportStoreFor(t *testing.T, secret string) *PassportStore {
	t.Helper()
	aead, err := passportAEADForSecret(secret)
	if err != nil {
		t.Fatal(err)
	}
	return &PassportStore{aead: aead}
}

// seedSealedClients writes client credentials sealed by the given stores,
// one per entry.
func seedSealedClients(t *testing.T, path string, sealers map[string]*PassportStore) {
	t.Helper()
	db, err := bbolt.Open(path, 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Update(func(tx *bbolt.Tx) error {
		bucket, err := tx.CreateBucketIfNotExists([]byte(bucketClientCredentials))
		if err != nil {
			return err
		}
		for id, store := range sealers {
			sealed, err := store.seal("client", id, "principal", "token-"+id)
			if err != nil {
				return err
			}
			value, _ := json.Marshal(ClientCredential{ID: id, PrincipalID: "principal", DownloadCiphertext: sealed})
			if err := bucket.Put([]byte(id), value); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// openAllClients returns each client's token opened with store.
func openAllClients(t *testing.T, path string, store *PassportStore) (map[string]string, error) {
	t.Helper()
	db, err := bbolt.Open(path, 0o600, &bbolt.Options{ReadOnly: true, Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	out := map[string]string{}
	err = db.View(func(tx *bbolt.Tx) error {
		return tx.Bucket([]byte(bucketClientCredentials)).ForEach(func(k, v []byte) error {
			var c ClientCredential
			if err := json.Unmarshal(v, &c); err != nil {
				return err
			}
			plain, err := store.open("client", c.ID, c.PrincipalID, c.DownloadCiphertext)
			if err != nil {
				return err
			}
			out[c.ID] = plain
			return nil
		})
	})
	return out, err
}

func dbFileBytes(t *testing.T, path string) []byte {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	b, err := io.ReadAll(f)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestPassportV2KeyIsSeparateFromV1(t *testing.T) {
	v1 := passportStoreFor(t, testPassportV2Material)
	v2 := passportStoreFor(t, v2PassportSecret)
	sealed, err := v2.seal("client", "c1", "p1", "token")
	if err != nil {
		t.Fatal(err)
	}
	if got, err := v2.open("client", "c1", "p1", sealed); err != nil || got != "token" {
		t.Fatalf("v2 round trip = %q, %v", got, err)
	}
	// The same material without the prefix is a version 1 key and must not
	// open a version 2 record: the prefix selects the derivation.
	if _, err := v1.open("client", "c1", "p1", sealed); err == nil {
		t.Fatal("v1 derivation opened a v2 record")
	}
	// Binding: a record sealed for one purpose does not open for another.
	if _, err := v2.open("join", "c1", "p1", sealed); err == nil {
		t.Fatal("a client record opened as a join link")
	}
	tampered := append([]byte(nil), sealed...)
	tampered[len(tampered)-1] ^= 1
	if _, err := v2.open("client", "c1", "p1", tampered); err == nil {
		t.Fatal("tampered ciphertext opened")
	}
	for _, bad := range []string{"v2:", "v2:not-key-material-but-long-enough-to-pass", "v2:" + testPassportV2Material[:62]} {
		if _, err := passportAEADForSecret(bad); err == nil {
			t.Errorf("%.10q… accepted as a v2 key", bad)
		}
	}
}

func TestPassportRotationDryRunWritesNothing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "proxy.db")
	old := passportStoreFor(t, v1PassportSecret)
	seedSealedClients(t, path, map[string]*PassportStore{"a": old, "b": old})
	before := dbFileBytes(t, path)
	backups := t.TempDir()
	report, err := rotatePassportKey(path, v1PassportSecret, v2PassportSecret, passportRotationOptions{DryRun: true, BackupDir: backups})
	if err != nil || !report.DryRun || report.total(report.Resealed) != 2 {
		t.Fatalf("dry run report=%+v err=%v", report, err)
	}
	if !bytes.Equal(before, dbFileBytes(t, path)) {
		t.Fatal("dry run changed the database")
	}
	if entries, _ := os.ReadDir(backups); len(entries) != 0 {
		t.Fatal("dry run wrote a backup")
	}
}

func TestPassportRotationResumesAMixedDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "proxy.db")
	old, next := passportStoreFor(t, v1PassportSecret), passportStoreFor(t, v2PassportSecret)
	// Some records already moved, as after an interrupted or partial run.
	seedSealedClients(t, path, map[string]*PassportStore{"a": old, "b": next, "c": old})
	backups := t.TempDir()
	report, err := rotatePassportKey(path, v1PassportSecret, v2PassportSecret, passportRotationOptions{BackupDir: backups})
	if err != nil || report.Resealed["client"] != 2 || report.Current["client"] != 1 || report.Backup == "" {
		t.Fatalf("report=%+v err=%v", report, err)
	}
	got, err := openAllClients(t, path, next)
	if err != nil || len(got) != 3 || got["b"] != "token-b" {
		t.Fatalf("after rotation = %v, %v", got, err)
	}

	// A second run finds nothing to do and takes no backup.
	again, err := rotatePassportKey(path, v1PassportSecret, v2PassportSecret, passportRotationOptions{BackupDir: backups, Now: time.Now().Add(time.Minute)})
	if err != nil || again.total(again.Resealed) != 0 || again.Current["client"] != 3 || again.Backup != "" {
		t.Fatalf("repeat report=%+v err=%v", again, err)
	}

	// The backup holds the database as it was before the rotation and
	// restores by copying it back.
	restored := filepath.Join(t.TempDir(), "restored.db")
	if err := os.WriteFile(restored, dbFileBytes(t, report.Backup), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := openAllClients(t, restored, next); err == nil {
		t.Fatal("backup already holds rotated records")
	}
	byOld := map[string]string{}
	db, _ := bbolt.Open(restored, 0o600, &bbolt.Options{ReadOnly: true})
	_ = db.View(func(tx *bbolt.Tx) error {
		return tx.Bucket([]byte(bucketClientCredentials)).ForEach(func(k, v []byte) error {
			var c ClientCredential
			_ = json.Unmarshal(v, &c)
			if plain, err := old.open("client", c.ID, c.PrincipalID, c.DownloadCiphertext); err == nil {
				byOld[c.ID] = plain
			}
			return nil
		})
	})
	db.Close()
	if byOld["a"] != "token-a" || byOld["c"] != "token-c" {
		t.Fatalf("backup restore = %v", byOld)
	}
}

func TestPassportRotationRefusesUnsafeInputs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "proxy.db")
	old := passportStoreFor(t, v1PassportSecret)
	seedSealedClients(t, path, map[string]*PassportStore{"a": old})
	for name, target := range map[string]string{
		"version 1 target": "another-version-one-passport-key-0123",
		"weak material":    "v2:" + strings.Repeat("a", 64),
		"same key":         v1PassportSecret,
	} {
		if _, err := rotatePassportKey(path, v1PassportSecret, target, passportRotationOptions{BackupDir: t.TempDir()}); err == nil {
			t.Errorf("%s accepted", name)
		}
	}

	// A record neither key opens stops the rotation before any backup or
	// write, and the record is kept as it was.
	stranger := passportStoreFor(t, "a-third-unrelated-passport-key-material")
	seedSealedClients(t, path, map[string]*PassportStore{"z": stranger})
	before := dbFileBytes(t, path)
	backups := t.TempDir()
	if _, err := rotatePassportKey(path, v1PassportSecret, v2PassportSecret, passportRotationOptions{BackupDir: backups}); err == nil || !strings.Contains(err.Error(), "neither key opens") {
		t.Fatalf("unreadable record: err=%v", err)
	}
	if !bytes.Equal(before, dbFileBytes(t, path)) {
		t.Fatal("a failed rotation changed the database")
	}
	if entries, _ := os.ReadDir(backups); len(entries) != 0 {
		t.Fatal("a failed survey wrote a backup")
	}
}

func TestPassportRotationRefusesADatabaseInUse(t *testing.T) {
	path := filepath.Join(t.TempDir(), "proxy.db")
	seedSealedClients(t, path, map[string]*PassportStore{"a": passportStoreFor(t, v1PassportSecret)})
	running, err := bbolt.Open(path, 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer running.Close()
	if _, err := rotatePassportKey(path, v1PassportSecret, v2PassportSecret, passportRotationOptions{BackupDir: t.TempDir()}); err == nil || !strings.Contains(err.Error(), "stop the server first") {
		t.Fatalf("rotation ran against a database in use: %v", err)
	}
}
