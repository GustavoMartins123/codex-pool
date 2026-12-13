package bruteforce

import (
	"testing"
	"time"

	"go.etcd.io/bbolt"
)

func TestBoltBanStorePersistsByNamespace(t *testing.T) {
	db, err := bbolt.Open(t.TempDir()+"/passport.db", 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Update(func(tx *bbolt.Tx) error {
		_, err := tx.CreateBucket([]byte(BanBucket))
		return err
	}); err != nil {
		t.Fatal(err)
	}

	store := NewBoltBanStore(db, "stable-salt", "ip")
	when := time.Date(2026, time.December, 13, 12, 34, 56, 0, time.UTC)
	key := store.Key("198.51.100.7")
	if err := store.SaveBan(key, when); err != nil {
		t.Fatal(err)
	}
	otherNamespace := NewBoltBanStore(db, "stable-salt", "account")
	if err := otherNamespace.SaveBan(otherNamespace.Key("user@example.test"), when); err != nil {
		t.Fatal(err)
	}

	bans, err := store.LoadBans()
	if err != nil {
		t.Fatal(err)
	}
	if got := bans[key]; !got.Equal(when) {
		t.Fatalf("ban timestamp = %v, want %v", got, when)
	}
	if len(bans) != 1 {
		t.Fatalf("IP namespace returned %d bans, want 1", len(bans))
	}
	if err := store.DeleteBans([]string{key}); err != nil {
		t.Fatal(err)
	}
	if bans, err := store.LoadBans(); err != nil || len(bans) != 0 {
		t.Fatalf("bans after delete = %v, err = %v", bans, err)
	}
}

func TestBoltBanStoreReportsMissingBucket(t *testing.T) {
	db, err := bbolt.Open(t.TempDir()+"/passport.db", 0o600, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	store := NewBoltBanStore(db, "stable-salt", "ip")
	if err := store.SaveBan("ip|key", time.Now()); err == nil {
		t.Fatal("SaveBan succeeded without the auth ban bucket")
	}
	if _, err := store.LoadBans(); err == nil {
		t.Fatal("LoadBans succeeded without the auth ban bucket")
	}
}
