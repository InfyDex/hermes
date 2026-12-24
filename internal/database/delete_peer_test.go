package database

import (
	"path/filepath"
	"testing"

	"github.com/hermes-scheduler/hermes/internal/models"
)

func peerWithRepo(t *testing.T) (*DB, *models.Peer) {
	t.Helper()
	db, err := New(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { db.Close() })
	peer := &models.Peer{NodeID: "node-a", Name: "a", Address: "http://a", PeerSecret: "s"}
	if err := db.UpsertPeer(peer); err != nil {
		t.Fatalf("UpsertPeer: %v", err)
	}
	r := &models.ReceiveRepo{PeerID: peer.ID, Username: "alpha", RepoName: "main", SealedRestPassword: "v1:x"}
	if err := db.CreateReceiveRepo(r); err != nil {
		t.Fatalf("CreateReceiveRepo: %v", err)
	}
	return db, peer
}

func TestDeletePeerIsAtomic(t *testing.T) {
	for _, table := range []string{"peers", "receive_repos"} {
		t.Run(table+" delete fails", func(t *testing.T) {
			db, peer := peerWithRepo(t)
			if _, err := db.conn.Exec(`CREATE TRIGGER deny BEFORE DELETE ON ` + table +
				` BEGIN SELECT RAISE(ABORT, 'denied'); END`); err != nil {
				t.Fatalf("create trigger: %v", err)
			}
			if err := db.DeletePeer(peer.ID); err == nil {
				t.Fatal("DeletePeer succeeded, want an error")
			}
			// Nothing was removed, so the peer is still there to be
			// removed again; no half-deleted state is left.
			got, err := db.GetPeer(peer.ID)
			if err != nil || got == nil {
				t.Errorf("peer = %v, err = %v, want it kept", got, err)
			}
			repo, err := db.GetReceiveRepoByPeer(peer.ID)
			if err != nil || repo == nil {
				t.Errorf("repo = %v, err = %v, want it kept", repo, err)
			}
		})
	}
}

func TestListReceiveReposSkipsMissingPeer(t *testing.T) {
	db, peer := peerWithRepo(t)
	if _, err := db.conn.Exec(`DELETE FROM peers WHERE id = ?`, peer.ID); err != nil {
		t.Fatalf("delete peer row: %v", err)
	}
	repos, err := db.ListReceiveRepos()
	if err != nil {
		t.Fatalf("ListReceiveRepos: %v", err)
	}
	if len(repos) != 0 {
		t.Errorf("repos = %+v, want the orphan not listed", repos)
	}
}
