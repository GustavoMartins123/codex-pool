package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"go.etcd.io/bbolt"
)

// sealedRecordKind describes one kind of record sealed with the Passport key:
// its bucket, the AEAD kind and the JSON fields that bind and hold the sealed
// value.
type sealedRecordKind struct {
	bucket string
	kind   string
	field  string
	// required makes a missing bucket or an empty sealed field an error, as
	// for client credentials, which always carry a download token.
	required bool
	// bind returns the record ID and principal the value was sealed for.
	bind func(record map[string]json.RawMessage) (id, principalID string, err error)
}

func jsonStringField(record map[string]json.RawMessage, name string) string {
	var value string
	_ = json.Unmarshal(record[name], &value)
	return value
}

func bindByIDAndPrincipal(record map[string]json.RawMessage) (string, string, error) {
	return jsonStringField(record, "id"), jsonStringField(record, "principal_id"), nil
}

// passportSealedKinds lists every record kind sealed with the Passport key,
// so a rotation leaves nothing the new key cannot open.
var passportSealedKinds = []sealedRecordKind{
	{bucket: bucketClientCredentials, kind: "client", field: "download_ciphertext", required: true, bind: bindByIDAndPrincipal},
	{bucket: bucketJoinLinks, kind: "join", field: "token_ciphertext", bind: bindByIDAndPrincipal},
	{bucket: bucketWebAuthnCredentials, kind: "webauthn", field: "ciphertext", bind: bindByIDAndPrincipal},
	{bucket: bucketRunnerPairings, kind: runnerReceiptKind, field: "receipt", bind: func(record map[string]json.RawMessage) (string, string, error) {
		return jsonStringField(record, "id") + "|" + jsonStringField(record, "issued_runner"), jsonStringField(record, "principal_id"), nil
	}},
}

// rotatePassportKey re-seals every record sealed with the Passport key (client
// download tokens, guest join links, passkeys and runner credential receipts)
// in one Bolt transaction. A record the old key cannot open fails the whole
// rotation. The server must be stopped because Bolt has a single writer and
// the process keeps the old AEAD in memory until restart.
func rotatePassportKey(dbPath, oldSecret, newSecret string) (int, error) {
	if oldSecret == "" || len(newSecret) < 32 || oldSecret == newSecret {
		return 0, errors.New("distinct POOL_AUTH_ENCRYPTION_KEY_OLD and POOL_AUTH_ENCRYPTION_KEY (at least 32 characters) are required")
	}
	info, err := os.Stat(dbPath)
	if err != nil {
		return 0, fmt.Errorf("open existing Passport database: %w", err)
	}
	if !info.Mode().IsRegular() {
		return 0, errors.New("Passport database path is not a regular file")
	}
	oldAEAD, err := passportAEADForSecret(oldSecret)
	if err != nil {
		return 0, err
	}
	newAEAD, err := passportAEADForSecret(newSecret)
	if err != nil {
		return 0, err
	}
	db, err := bbolt.Open(dbPath, 0o600, &bbolt.Options{Timeout: time.Second})
	if err != nil {
		return 0, fmt.Errorf("open Passport database (stop the server first): %w", err)
	}
	defer db.Close()
	oldStore := &PassportStore{aead: oldAEAD}
	newStore := &PassportStore{aead: newAEAD}
	count := 0
	err = db.Update(func(tx *bbolt.Tx) error {
		for _, sealed := range passportSealedKinds {
			n, err := resealBucket(tx, sealed, oldStore, newStore)
			if err != nil {
				return err
			}
			count += n
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return count, nil
}

func resealBucket(tx *bbolt.Tx, sealed sealedRecordKind, oldStore, newStore *PassportStore) (int, error) {
	bucket := tx.Bucket([]byte(sealed.bucket))
	if bucket == nil {
		if sealed.required {
			return 0, fmt.Errorf("%s bucket is missing", sealed.bucket)
		}
		return 0, nil
	}
	type update struct {
		key   []byte
		value []byte
	}
	var updates []update
	if err := bucket.ForEach(func(key, value []byte) error {
		var record map[string]json.RawMessage
		if err := json.Unmarshal(value, &record); err != nil {
			return fmt.Errorf("decode %s record %q: %w", sealed.kind, key, err)
		}
		var ciphertext []byte
		if raw, ok := record[sealed.field]; ok && string(raw) != "null" {
			if err := json.Unmarshal(raw, &ciphertext); err != nil {
				return fmt.Errorf("decode %s record %q: %w", sealed.kind, key, err)
			}
		}
		id, principalID, err := sealed.bind(record)
		if err != nil {
			return err
		}
		if len(ciphertext) == 0 {
			if sealed.required {
				return fmt.Errorf("%s record %q has incomplete sealed data", sealed.kind, key)
			}
			return nil
		}
		if id == "" || principalID == "" || (sealed.required && id != string(key)) {
			return fmt.Errorf("%s record %q has incomplete sealed data", sealed.kind, key)
		}
		plaintext, err := oldStore.open(sealed.kind, id, principalID, ciphertext)
		if err != nil {
			return fmt.Errorf("decrypt %s record %q: %w", sealed.kind, key, err)
		}
		resealed, err := newStore.seal(sealed.kind, id, principalID, plaintext)
		if err != nil {
			return fmt.Errorf("encrypt %s record %q: %w", sealed.kind, key, err)
		}
		if record[sealed.field], err = json.Marshal(resealed); err != nil {
			return err
		}
		encoded, err := json.Marshal(record)
		if err != nil {
			return err
		}
		updates = append(updates, update{key: append([]byte(nil), key...), value: encoded})
		return nil
	}); err != nil {
		return 0, err
	}
	for _, item := range updates {
		if err := bucket.Put(item.key, item.value); err != nil {
			return 0, err
		}
	}
	return len(updates), nil
}
