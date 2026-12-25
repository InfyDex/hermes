package database

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hermes-scheduler/hermes/internal/models"
)

func newPairDB(t *testing.T, path string) *DB {
	t.Helper()
	db, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func addPairPeer(t *testing.T, db *DB, nodeID, address string) *models.Peer {
	t.Helper()
	p := &models.Peer{NodeID: nodeID, Name: nodeID, Address: address, PeerSecret: "s"}
	if err := db.UpsertPeer(p); err != nil {
		t.Fatal(err)
	}
	return p
}

func wantKeys(t *testing.T, db *DB, id int64, key, pending string) {
	t.Helper()
	p, err := db.GetPeer(id)
	if err != nil || p == nil {
		t.Fatalf("GetPeer: %v, %v", p, err)
	}
	if p.PairKey != key || p.PairKeyPending != pending {
		t.Fatalf("keys = %q, %q; want %q, %q", p.PairKey, p.PairKeyPending, key, pending)
	}
}

func TestPeerPairKeySetPromote(t *testing.T) {
	db := newPairDB(t, filepath.Join(t.TempDir(), "jobs.db"))
	id := addPairPeer(t, db, "n1", "http://a").ID
	wantKeys(t, db, id, "", "")

	if err := db.PromotePeerPairKey(id, ""); err == nil {
		t.Fatal("promoted with nothing pending")
	}
	if err := db.SetPeerPairKeyPending(id, "k1"); err != nil {
		t.Fatal(err)
	}
	wantKeys(t, db, id, "", "k1")
	if err := db.PromotePeerPairKey(id, "other"); err == nil {
		t.Fatal("promoted a key that is not pending")
	}
	if err := db.PromotePeerPairKey(id, "k1"); err != nil {
		t.Fatal(err)
	}
	wantKeys(t, db, id, "k1", "")

	if err := db.SetPeerPairKeyPending(id, "k2"); err != nil {
		t.Fatal(err)
	}
	wantKeys(t, db, id, "k1", "k2")
	if err := db.SetPeerPairKey(id, "k3"); err != nil {
		t.Fatal(err)
	}
	wantKeys(t, db, id, "k3", "")

	if err := db.SetPeerPairKey(id+100, "k"); err == nil {
		t.Fatal("set on a missing peer succeeded")
	}
}

func TestUpsertPeerPreservesPairKeys(t *testing.T) {
	db := newPairDB(t, filepath.Join(t.TempDir(), "jobs.db"))
	p := addPairPeer(t, db, "n1", "http://a")
	if err := db.SetPeerPairKey(p.ID, "k1"); err != nil {
		t.Fatal(err)
	}
	if err := db.SetPeerPairKeyPending(p.ID, "k2"); err != nil {
		t.Fatal(err)
	}

	// By ID, by node ID, and by address; none of the inputs carry keys.
	for _, in := range []models.Peer{
		{ID: p.ID, NodeID: "n1", Name: "x", Address: "http://a", PeerSecret: "s"},
		{NodeID: "n1", Name: "y", Address: "http://b", PeerSecret: "s2"},
		{Name: "z", Address: "http://b", PeerSecret: "s3"},
	} {
		if err := db.UpsertPeer(&in); err != nil {
			t.Fatal(err)
		}
		wantKeys(t, db, p.ID, "k1", "k2")
	}
}

func TestUpsertPeerMergeKeepsPairKeys(t *testing.T) {
	db := newPairDB(t, filepath.Join(t.TempDir(), "jobs.db"))
	first := addPairPeer(t, db, "n1", "http://a")
	second := addPairPeer(t, db, "tmp", "http://b")
	if _, err := db.conn.Exec(`UPDATE peers SET node_id = 'n1' WHERE id = ?`, second.ID); err != nil {
		t.Fatal(err)
	}
	survivor, err := db.GetPeerByNodeID("n1")
	if err != nil {
		t.Fatal(err)
	}
	other := first.ID
	if survivor.ID == first.ID {
		other = second.ID
	}
	if err := db.SetPeerPairKey(other, "k1"); err != nil {
		t.Fatal(err)
	}
	addPairPeer(t, db, "n1", "http://c")
	wantKeys(t, db, survivor.ID, "k1", "")
}

func TestPeerPairKeysNotInJSON(t *testing.T) {
	b, err := json.Marshal(models.Peer{PairKey: "secret-key", PairKeyPending: "secret-pending"})
	if err != nil {
		t.Fatal(err)
	}
	if s := string(b); strings.Contains(s, "secret-") || strings.Contains(strings.ToLower(s), "pair") {
		t.Fatalf("pair keys serialized: %s", s)
	}
}

func TestMigrateExistingPeersTable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "jobs.db")
	old, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = old.Exec(`
		CREATE TABLE peers (
			id INTEGER PRIMARY KEY AUTOINCREMENT,
			node_id TEXT NOT NULL DEFAULT '',
			name TEXT NOT NULL,
			address TEXT NOT NULL UNIQUE,
			peer_secret TEXT NOT NULL,
			status TEXT NOT NULL DEFAULT 'unknown',
			last_seen_at DATETIME,
			created_at DATETIME NOT NULL DEFAULT CURRENT_TIMESTAMP
		);
		INSERT INTO peers (node_id, name, address, peer_secret) VALUES ('n1', 'a', 'http://a', 's');`)
	if err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	db := newPairDB(t, path)
	wantKeys(t, db, 1, "", "")
	if err := db.SetPeerPairKey(1, "k1"); err != nil {
		t.Fatal(err)
	}
	// Migrating again must keep the data.
	wantKeys(t, newPairDB(t, path), 1, "k1", "")
}
