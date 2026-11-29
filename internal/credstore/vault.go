package credstore

import (
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"codex-pool-proxy/internal/atomicfile"
)

// Vault owns the store used by this application's account files.
type Vault struct {
	Store  Store
	Writer atomicfile.Writer
	// OnPersist, when set, receives the path and at-rest bytes of every
	// PersistJSON write just before they are written, so a file watcher
	// never sees the new file before it knows the bytes.
	OnPersist func(path string, atRest []byte)
}

// KeyedStoreFromEnv requires a master key and accepts an explicitly configured rotation key.
func KeyedStoreFromEnv() (*KeyedStore, error) {
	raw := strings.TrimSpace(os.Getenv("POOL_CREDENTIAL_KEY"))
	if raw == "" {
		return nil, fmt.Errorf("POOL_CREDENTIAL_KEY is required")
	}
	version := 1
	if v := strings.TrimSpace(os.Getenv("POOL_CREDENTIAL_KEY_VERSION")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n <= 0 {
			return nil, fmt.Errorf("POOL_CREDENTIAL_KEY_VERSION must be a positive integer")
		}
		version = n
	}
	current, err := ParseKey(version, raw)
	if err != nil {
		return nil, err
	}
	var previous *Key
	if prevRaw := strings.TrimSpace(os.Getenv("POOL_CREDENTIAL_KEY_PREVIOUS")); prevRaw != "" {
		prevVersion := version - 1
		if v := strings.TrimSpace(os.Getenv("POOL_CREDENTIAL_KEY_PREVIOUS_VERSION")); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n <= 0 {
				return nil, fmt.Errorf("POOL_CREDENTIAL_KEY_PREVIOUS_VERSION must be a positive integer")
			}
			prevVersion = n
		}
		prev, err := ParseKey(prevVersion, prevRaw)
		if err != nil {
			return nil, err
		}
		previous = &prev
	}
	return NewKeyedStore(current, previous)
}

// ReadAccountFile reads a credential file and decodes it through the vault.
func (v Vault) ReadAccountFile(path string) ([]byte, error) {
	return ReadFile(v.Store, path)
}

// WriteAccountFile encodes plaintext JSON into its at-rest form and writes it
// atomically with owner-only permissions. Every path that persists an account
// credential file must go through this (or AtomicWriteJSON) so the vault
// cannot be bypassed by a handler that forgets to encode.
func (v Vault) WriteAccountFile(path string, plaintext []byte) error {
	return v.writeAccountFile(path, plaintext, nil)
}

// writeAccountFile hands the encoded bytes to beforeWrite, when set, before
// replacing the file.
func (v Vault) writeAccountFile(path string, plaintext []byte, beforeWrite func(path string, atRest []byte)) error {
	if v.Store == nil {
		return fmt.Errorf("credential store is not initialized")
	}
	payload, err := v.Store.Encode(plaintext)
	if err != nil {
		return fmt.Errorf("encode credential file %s: %w", path, err)
	}
	if beforeWrite != nil {
		beforeWrite(path, payload)
	}
	return v.Writer.WriteFile(path, payload)
}

func (v Vault) AtomicWriteJSON(path string, data any) error {
	updated, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return err
	}
	return v.WriteAccountFile(path, updated)
}

// PersistJSON writes an account's in-memory state back to its file, like
// AtomicWriteJSON, and reports the at-rest bytes to OnPersist. Use it only
// when memory already holds what the file will say, so a watcher can skip
// reloading a file the process wrote itself.
func (v Vault) PersistJSON(path string, data any) error {
	updated, err := json.MarshalIndent(data, "", "  ")
	if err != nil {
		return err
	}
	return v.writeAccountFile(path, updated, v.OnPersist)
}

// MigrateFiles brings every account file in the pool directory to
// the current key state: plaintext files get encrypted and envelopes under
// the previous key get re-encrypted. Returns files encrypted and rotated.
func (v Vault) MigrateFiles(poolDir string) (int, int, error) {
	keyed, ok := v.Store.(*KeyedStore)
	if !ok || keyed == nil {
		return 0, 0, fmt.Errorf("credential migration requires a keyed store")
	}
	encrypted, rotated := 0, 0
	err := filepath.Walk(poolDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() || !strings.HasSuffix(info.Name(), ".json") {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return fmt.Errorf("read %s: %w", path, err)
		}
		if !IsEncrypted(raw) {
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(raw, &fields); err != nil || fields == nil {
				return fmt.Errorf("invalid credential JSON %s", path)
			}
			if _, exists := fields["cpvault"]; exists {
				return fmt.Errorf("malformed credential envelope %s", path)
			}
			atRest, err := keyed.Encode(raw)
			if err != nil {
				return fmt.Errorf("encrypt %s: %w", path, err)
			}
			if err := v.Writer.WriteFile(path, atRest); err != nil {
				return fmt.Errorf("write %s: %w", path, err)
			}
			encrypted++
			return nil
		}
		var probe struct {
			KV int `json:"kv"`
		}
		plain, err := keyed.Decode(raw)
		if err != nil {
			return fmt.Errorf("authenticate %s: %w", path, err)
		}
		if err := json.Unmarshal(raw, &probe); err != nil {
			return fmt.Errorf("inspect %s: %w", path, err)
		}
		if probe.KV == keyed.CurrentVersion() {
			return nil
		}
		atRest, err := keyed.Encode(plain)
		if err != nil {
			return fmt.Errorf("re-encrypt %s: %w", path, err)
		}
		if err := v.Writer.WriteFile(path, atRest); err != nil {
			return fmt.Errorf("write %s: %w", path, err)
		}
		rotated++
		return nil
	})
	return encrypted, rotated, err
}

// DecryptFiles reverts every encrypted account file to plaintext.
// Rollback path for the -decrypt-credentials flag; requires the master key.
func (v Vault) DecryptFiles(poolDir string) (int, error) {
	keyed, ok := v.Store.(*KeyedStore)
	if !ok || keyed == nil {
		return 0, fmt.Errorf("credential decryption requires POOL_CREDENTIAL_KEY")
	}
	count := 0
	err := filepath.Walk(poolDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() || !strings.HasSuffix(info.Name(), ".json") {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if !IsEncrypted(raw) {
			return nil
		}
		plain, err := keyed.Decode(raw)
		if err != nil {
			return fmt.Errorf("decrypt %s: %w", path, err)
		}
		if err := v.Writer.WriteFile(path, plain); err != nil {
			return err
		}
		count++
		return nil
	})
	return count, err
}

type CheckStats struct {
	Checked   int
	Current   int
	Previous  int
	Plaintext int
	Failures  []string
}

type envelopeProbe struct {
	KeyVer int `json:"kv"`
}

// VerifyFiles decodes every credential file with the configured
// vault. Traversal errors fail the check; files are classified as current,
// previous-key (rotation window, not yet re-encrypted), plaintext, or
// failures. Used by the -check-credentials flag.
func (v Vault) VerifyFiles(poolDir string) (CheckStats, error) {
	var stats CheckStats
	keyed, ok := v.Store.(*KeyedStore)
	if !ok || keyed == nil {
		return stats, fmt.Errorf("credential verification requires a keyed store")
	}
	err := filepath.Walk(poolDir, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if info.IsDir() || !strings.HasSuffix(info.Name(), ".json") {
			return nil
		}
		stats.Checked++
		raw, err := os.ReadFile(path)
		if err != nil {
			stats.Failures = append(stats.Failures, path+": "+err.Error())
			return nil
		}
		if !IsEncrypted(raw) {
			stats.Plaintext++
			stats.Failures = append(stats.Failures, path+": file is not encrypted; start the server once with POOL_CREDENTIAL_KEY to migrate it")
			return nil
		}
		if _, err := v.Store.Decode(raw); err != nil {
			stats.Failures = append(stats.Failures, path+": "+err.Error())
			return nil
		}
		var probe envelopeProbe
		if err := json.Unmarshal(raw, &probe); err != nil {
			return fmt.Errorf("inspect credential envelope %s: %w", path, err)
		}
		if probe.KeyVer != keyed.CurrentVersion() {
			stats.Previous++
			return nil
		}
		stats.Current++
		return nil
	})
	if err != nil {
		return stats, fmt.Errorf("walk %s: %w", poolDir, err)
	}
	return stats, nil
}

// OpenVault migrates the pool before the application loads credentials.
func OpenVault(poolDir string) (Vault, error) {
	store, err := KeyedStoreFromEnv()
	if err != nil {
		return Vault{}, err
	}
	vault := Vault{Store: store}
	encrypted, rotated, err := vault.MigrateFiles(poolDir)
	if err != nil {
		return Vault{}, err
	}
	if encrypted > 0 || rotated > 0 {
		log.Printf("credential vault: encrypted %d file(s), rotated %d file(s) to the current key", encrypted, rotated)
	} else {
		log.Printf("credential vault: all credential files already encrypted at the current key version")
	}
	return vault, nil
}
