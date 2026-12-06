package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.etcd.io/bbolt"

	"codex-pool-proxy/internal/secretkey"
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

// passportRotationOptions controls a Passport key rotation.
type passportRotationOptions struct {
	// DryRun reports what the rotation would change without writing.
	DryRun bool
	// BackupDir receives a verified copy of the database before the first
	// write. Empty puts it next to the database.
	BackupDir string
	Now       time.Time
}

// passportRotationReport says what a rotation found and did.
type passportRotationReport struct {
	// Resealed counts the records moved to the new key, per kind; in a dry
	// run, the records that would move.
	Resealed map[string]int
	// Current counts the records the new key already opens, per kind.
	Current map[string]int
	DryRun  bool
	// Backup is the verified database copy taken before writing.
	Backup string
}

func (r passportRotationReport) total(counts map[string]int) int {
	n := 0
	for _, c := range counts {
		n += c
	}
	return n
}

// rotatePassportKey re-seals every record sealed with the Passport key
// (client download tokens, guest join links, passkeys and runner credential
// receipts) under a new version 2 key.
//
// It is idempotent and safe to repeat: a record the new key already opens is
// left alone, so a rotation that was interrupted, or run twice, finishes
// without touching finished records. A record neither key opens fails the
// whole rotation and nothing is written; no record is ever dropped or
// blanked. Before the first write it copies the database and checks the
// copy; all writes happen in one Bolt transaction, and every record is
// opened with the new key afterwards. The server must be stopped: Bolt has a
// single writer, and the process keeps the old key in memory until restart.
func rotatePassportKey(dbPath, oldSecret, newSecret string, opts passportRotationOptions) (passportRotationReport, error) {
	report := passportRotationReport{Resealed: map[string]int{}, Current: map[string]int{}, DryRun: opts.DryRun}
	if oldSecret == "" || oldSecret == newSecret {
		return report, errors.New("distinct POOL_AUTH_ENCRYPTION_KEY_OLD and POOL_AUTH_ENCRYPTION_KEY are required")
	}
	material, v2 := strings.CutPrefix(newSecret, passportKeyV2Prefix)
	if !v2 {
		return report, fmt.Errorf("the new POOL_AUTH_ENCRYPTION_KEY must be a version 2 key: %s followed by the output of openssl rand -hex 32", passportKeyV2Prefix)
	}
	if err := secretkey.Check("POOL_AUTH_ENCRYPTION_KEY", material, 32); err != nil {
		return report, err
	}
	if opts.Now.IsZero() {
		opts.Now = time.Now()
	}
	info, err := os.Stat(dbPath)
	if err != nil {
		return report, fmt.Errorf("open existing Passport database: %w", err)
	}
	if !info.Mode().IsRegular() {
		return report, errors.New("Passport database path is not a regular file")
	}
	oldAEAD, err := passportAEADForSecret(oldSecret)
	if err != nil {
		return report, err
	}
	newAEAD, err := passportAEADForSecret(newSecret)
	if err != nil {
		return report, err
	}
	db, err := bbolt.Open(dbPath, 0o600, &bbolt.Options{Timeout: time.Second, ReadOnly: opts.DryRun})
	if err != nil {
		return report, fmt.Errorf("open Passport database (stop the server first): %w", err)
	}
	defer db.Close()
	oldStore := &PassportStore{aead: oldAEAD}
	newStore := &PassportStore{aead: newAEAD}

	// Survey first: a record neither key opens stops the rotation before any
	// backup or write.
	if err := db.View(func(tx *bbolt.Tx) error {
		for _, sealed := range passportSealedKinds {
			if _, err := resealBucket(tx, sealed, oldStore, newStore, &report, false); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return report, err
	}
	if opts.DryRun || report.total(report.Resealed) == 0 {
		return report, nil
	}

	backup, err := backupBoltDatabase(db, dbPath, opts.BackupDir, "pre-passport-rotation", opts.Now)
	if err != nil {
		return report, err
	}
	report.Backup = backup
	report.Resealed, report.Current = map[string]int{}, map[string]int{}
	if err := db.Update(func(tx *bbolt.Tx) error {
		for _, sealed := range passportSealedKinds {
			if _, err := resealBucket(tx, sealed, oldStore, newStore, &report, true); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return report, err
	}
	// Verify: after the rotation, the new key alone opens every record.
	verify := passportRotationReport{Resealed: map[string]int{}, Current: map[string]int{}}
	if err := db.View(func(tx *bbolt.Tx) error {
		for _, sealed := range passportSealedKinds {
			if _, err := resealBucket(tx, sealed, newStore, newStore, &verify, false); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return report, fmt.Errorf("verify rotated records (restore %s if this persists): %w", backup, err)
	}
	return report, nil
}

// backupBoltDatabase copies the database from a read transaction, so the
// copy is consistent, then opens the copy and checks every page before
// returning its path.
func backupBoltDatabase(db *bbolt.DB, dbPath, dir, label string, now time.Time) (string, error) {
	if dir == "" {
		dir = filepath.Dir(dbPath)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("create backup directory: %w", err)
	}
	path := filepath.Join(dir, filepath.Base(dbPath)+"."+label+"-"+now.UTC().Format("20060102T150405Z")+".bak")
	if _, err := os.Stat(path); err == nil {
		return "", fmt.Errorf("backup %s already exists", path)
	}
	if err := db.View(func(tx *bbolt.Tx) error { return tx.CopyFile(path, 0o600) }); err != nil {
		return "", fmt.Errorf("back up database: %w", err)
	}
	copyDB, err := bbolt.Open(path, 0o600, &bbolt.Options{Timeout: time.Second, ReadOnly: true})
	if err != nil {
		return "", fmt.Errorf("open backup %s: %w", path, err)
	}
	defer copyDB.Close()
	if err := copyDB.View(func(tx *bbolt.Tx) error {
		for err := range tx.Check() {
			return err
		}
		return nil
	}); err != nil {
		return "", fmt.Errorf("backup %s failed its integrity check: %w", path, err)
	}
	return path, nil
}

// resealBucket walks one sealed record kind. A record the new key opens
// counts as current; one only the old key opens counts as resealed and, when
// write is set, is sealed again with the new key. A record neither key
// opens is an error.
func resealBucket(tx *bbolt.Tx, sealed sealedRecordKind, oldStore, newStore *PassportStore, report *passportRotationReport, write bool) (int, error) {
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
		if _, err := newStore.open(sealed.kind, id, principalID, ciphertext); err == nil {
			report.Current[sealed.kind]++
			return nil
		}
		plaintext, err := oldStore.open(sealed.kind, id, principalID, ciphertext)
		if err != nil {
			return fmt.Errorf("decrypt %s record %q: neither key opens it: %w", sealed.kind, key, err)
		}
		report.Resealed[sealed.kind]++
		if !write {
			return nil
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
