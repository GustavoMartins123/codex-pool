package main

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"go.etcd.io/bbolt"
)

// testPassportV2Material is 256-bit key material for version 2 test keys.
const testPassportV2Material = "5e8a2f1c9b7d3046e1a5c9f2d7b3086a4e1f5c9d2b7a3068e4f1a5c9d2b6e8f0"

func TestRotatePassportKeyIsAtomic(t *testing.T) {
	const oldSecret = "old-development-passport-key"
	const newSecret = "v2:" + testPassportV2Material
	oldAEAD, err := passportAEADForSecret(oldSecret)
	if err != nil {
		t.Fatal(err)
	}
	oldStore := &PassportStore{aead: oldAEAD}
	path := filepath.Join(t.TempDir(), "proxy.db")
	db, err := bbolt.Open(path, 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	first, err := oldStore.seal("client", "first", "principal", "download-token-one")
	if err != nil {
		t.Fatal(err)
	}
	second, err := oldStore.seal("client", "second", "principal", "download-token-two")
	if err != nil {
		t.Fatal(err)
	}
	put := func(id string, ciphertext []byte) {
		t.Helper()
		client := ClientCredential{ID: id, PrincipalID: "principal", DownloadCiphertext: ciphertext}
		value, err := json.Marshal(client)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Update(func(tx *bbolt.Tx) error {
			bucket, err := tx.CreateBucketIfNotExists([]byte(bucketClientCredentials))
			if err != nil {
				return err
			}
			return bucket.Put([]byte(id), value)
		}); err != nil {
			t.Fatal(err)
		}
	}
	put("first", first)
	put("second", []byte("corrupt"))
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := rotatePassportKey(path, oldSecret, newSecret, passportRotationOptions{BackupDir: t.TempDir()}); err == nil {
		t.Fatal("rotation accepted a corrupt record")
	}
	db, err = bbolt.Open(path, 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.View(func(tx *bbolt.Tx) error {
		var client ClientCredential
		if err := json.Unmarshal(tx.Bucket([]byte(bucketClientCredentials)).Get([]byte("first")), &client); err != nil {
			return err
		}
		if _, err := oldStore.open("client", client.ID, client.PrincipalID, client.DownloadCiphertext); err != nil {
			t.Fatal("failed rotation changed the first record:", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db, err = bbolt.Open(path, 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	put("second", second)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	report, err := rotatePassportKey(path, oldSecret, newSecret, passportRotationOptions{BackupDir: t.TempDir()})
	if err != nil || report.total(report.Resealed) != 2 {
		t.Fatalf("rotate report=%+v err=%v", report, err)
	}
	newAEAD, err := passportAEADForSecret(newSecret)
	if err != nil {
		t.Fatal(err)
	}
	newStore := &PassportStore{aead: newAEAD}
	db, err = bbolt.Open(path, 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.View(func(tx *bbolt.Tx) error {
		for id, expected := range map[string]string{"first": "download-token-one", "second": "download-token-two"} {
			var client ClientCredential
			if err := json.Unmarshal(tx.Bucket([]byte(bucketClientCredentials)).Get([]byte(id)), &client); err != nil {
				return err
			}
			got, err := newStore.open("client", client.ID, client.PrincipalID, client.DownloadCiphertext)
			if err != nil || got != expected {
				t.Fatalf("rotated %s: token=%q err=%v", id, got, err)
			}
			if _, err := oldStore.open("client", client.ID, client.PrincipalID, client.DownloadCiphertext); err == nil {
				t.Fatalf("old key still decrypts %s", id)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestRotatePassportKeyResealsEverySealedKind(t *testing.T) {
	const oldSecret = "old-development-passport-key"
	const newSecret = "v2:" + testPassportV2Material
	oldAEAD, err := passportAEADForSecret(oldSecret)
	if err != nil {
		t.Fatal(err)
	}
	newAEAD, err := passportAEADForSecret(newSecret)
	if err != nil {
		t.Fatal(err)
	}
	oldStore, newStore := &PassportStore{aead: oldAEAD}, &PassportStore{aead: newAEAD}
	seal := func(kind, id, principal, plaintext string) []byte {
		t.Helper()
		sealed, err := oldStore.seal(kind, id, principal, plaintext)
		if err != nil {
			t.Fatal(err)
		}
		return sealed
	}
	type seeded struct {
		bucket, key, field, kind, id, plaintext string
		record                                  map[string]any
	}
	records := []seeded{
		{bucketClientCredentials, "client-1", "download_ciphertext", "client", "client-1", "download-token", nil},
		{bucketJoinLinks, "link-1", "token_ciphertext", "join", "link-1", "join-token", nil},
		{bucketWebAuthnCredentials, "passkey-1", "ciphertext", "webauthn", "passkey-1", `{"credential":"data"}`, nil},
		{bucketRunnerPairings, "pairing-1", "receipt", runnerReceiptKind, "pairing-1|runner-1", "pool-runner-token", nil},
	}
	path := filepath.Join(t.TempDir(), "proxy.db")
	db, err := bbolt.Open(path, 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.Update(func(tx *bbolt.Tx) error {
		for _, r := range records {
			bucket, err := tx.CreateBucketIfNotExists([]byte(r.bucket))
			if err != nil {
				return err
			}
			record := map[string]any{"id": r.key, "principal_id": "principal", r.field: seal(r.kind, r.id, "principal", r.plaintext)}
			if r.bucket == bucketRunnerPairings {
				record["issued_runner"] = "runner-1"
			}
			value, _ := json.Marshal(record)
			if err := bucket.Put([]byte(r.key), value); err != nil {
				return err
			}
		}
		// A pairing without a receipt has nothing to reseal.
		bare, _ := json.Marshal(map[string]any{"id": "pairing-2", "principal_id": "principal"})
		return tx.Bucket([]byte(bucketRunnerPairings)).Put([]byte("pairing-2"), bare)
	}); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	report, err := rotatePassportKey(path, oldSecret, newSecret, passportRotationOptions{BackupDir: t.TempDir()})
	if err != nil || report.total(report.Resealed) != len(records) {
		t.Fatalf("rotate report=%+v err=%v", report, err)
	}
	db, err = bbolt.Open(path, 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.View(func(tx *bbolt.Tx) error {
		for _, r := range records {
			var record map[string]json.RawMessage
			if err := json.Unmarshal(tx.Bucket([]byte(r.bucket)).Get([]byte(r.key)), &record); err != nil {
				return err
			}
			var ciphertext []byte
			if err := json.Unmarshal(record[r.field], &ciphertext); err != nil {
				return err
			}
			if got, err := newStore.open(r.kind, r.id, "principal", ciphertext); err != nil || got != r.plaintext {
				t.Fatalf("%s: new key opened %q, %v", r.kind, got, err)
			}
			if _, err := oldStore.open(r.kind, r.id, "principal", ciphertext); err == nil {
				t.Fatalf("%s: the old key still opens the record", r.kind)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
