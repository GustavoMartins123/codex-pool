package bruteforce

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"time"

	"go.etcd.io/bbolt"
)

// BanBucket is the Bolt bucket used for persisted authentication bans.
const BanBucket = "auth_bans"

// Database is the persistence boundary needed by BoltBanStore.
type Database interface {
	View(func(*bbolt.Tx) error) error
	Update(func(*bbolt.Tx) error) error
}

// BoltBanStore persists a tracker's active bans in a Bolt database. Keys are
// HMACs under the pool's stable analytics salt, so no client address or login
// is written to disk.
type BoltBanStore struct {
	database      Database
	analyticsSalt string
	namespace     string
}

// NewBoltBanStore creates a ban store for one namespace in database.
func NewBoltBanStore(database Database, analyticsSalt, namespace string) *BoltBanStore {
	return &BoltBanStore{
		database:      database,
		analyticsSalt: analyticsSalt,
		namespace:     namespace,
	}
}

func (s *BoltBanStore) Key(client string) string {
	mac := hmac.New(sha256.New, []byte(s.analyticsSalt))
	_, _ = mac.Write([]byte(s.namespace + "|" + client))
	return s.namespace + "|" + hex.EncodeToString(mac.Sum(nil))
}

func (s *BoltBanStore) SaveBan(key string, bannedAt time.Time) error {
	return s.database.Update(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket([]byte(BanBucket))
		if bucket == nil {
			return errors.New("auth bans unavailable")
		}
		return bucket.Put([]byte(key), []byte(bannedAt.UTC().Format(time.RFC3339Nano)))
	})
}

func (s *BoltBanStore) DeleteBans(keys []string) error {
	return s.database.Update(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket([]byte(BanBucket))
		if bucket == nil {
			return errors.New("auth bans unavailable")
		}
		for _, key := range keys {
			if err := bucket.Delete([]byte(key)); err != nil {
				return err
			}
		}
		return nil
	})
}

// LoadBans returns this namespace's bans. An unreadable timestamp loads as the
// zero time, which the tracker treats as expired and deletes.
func (s *BoltBanStore) LoadBans() (map[string]time.Time, error) {
	bans := map[string]time.Time{}
	prefix := []byte(s.namespace + "|")
	err := s.database.View(func(tx *bbolt.Tx) error {
		bucket := tx.Bucket([]byte(BanBucket))
		if bucket == nil {
			return errors.New("auth bans unavailable")
		}
		cursor := bucket.Cursor()
		for key, value := cursor.Seek(prefix); key != nil && bytes.HasPrefix(key, prefix); key, value = cursor.Next() {
			bannedAt, _ := time.Parse(time.RFC3339Nano, string(value))
			bans[string(key)] = bannedAt
		}
		return nil
	})
	return bans, err
}
