package database_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hermes-scheduler/hermes/internal/backup"
	"github.com/hermes-scheduler/hermes/internal/database"
	"github.com/hermes-scheduler/hermes/internal/models"
	"github.com/hermes-scheduler/hermes/internal/testutil"
)

func addPeer(t *testing.T, db *database.DB, nodeID, address string) int64 {
	t.Helper()
	p := &models.Peer{NodeID: nodeID, Name: address, Address: address, PeerSecret: "s"}
	if err := db.UpsertPeer(p); err != nil {
		t.Fatalf("UpsertPeer: %v", err)
	}
	return p.ID
}

func testReceiveRepo(peerID int64, user string) *models.ReceiveRepo {
	return &models.ReceiveRepo{PeerID: peerID, Username: user, RepoName: "main", SealedRestPassword: "v1:x"}
}

func TestReceiveSettings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "r.db")
	db := testutil.TestDBAtPath(t, path)
	s, err := db.GetReceiveSettings()
	if err != nil || s.Enabled {
		t.Fatalf("default = %+v, %v; want disabled", s, err)
	}
	for _, want := range []bool{true, false, true} {
		if err := db.SetReceiveEnabled(want); err != nil {
			t.Fatalf("set: %v", err)
		}
		if s, err = db.GetReceiveSettings(); err != nil || s.Enabled != want || s.UpdatedAt.IsZero() {
			t.Fatalf("got %+v, %v; want %v", s, err, want)
		}
	}
	// Migrating an existing database again keeps its contents.
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	db = testutil.TestDBAtPath(t, path)
	if s, err = db.GetReceiveSettings(); err != nil || !s.Enabled {
		t.Fatalf("after reopen = %+v, %v", s, err)
	}
}

func TestReceiveRepoCRUDAndSealing(t *testing.T) {
	db := testutil.TestDB(t)
	sealer, err := backup.NewSealer(strings.Repeat("k", 32))
	if err != nil {
		t.Fatal(err)
	}
	rest, err := sealer.Seal("rest-plaintext")
	if err != nil {
		t.Fatal(err)
	}
	repo, err := sealer.Seal("repo-plaintext")
	if err != nil {
		t.Fatal(err)
	}

	r := testReceiveRepo(addPeer(t, db, "n1", "http://a"), "alpha")
	r.SealedRestPassword, r.SealedRepoPassword = rest, repo
	r.QuotaBytes = 1 << 30
	r.Retention = models.BackupRetention{KeepLast: 1, KeepDaily: 2, KeepWeekly: 3, KeepMonthly: 4, KeepYearly: 5}
	if err := db.CreateReceiveRepo(r); err != nil {
		t.Fatalf("create: %v", err)
	}
	if r.RepoPath() != "alpha/main" {
		t.Fatalf("RepoPath = %q", r.RepoPath())
	}

	got, err := db.GetReceiveRepo(r.ID)
	if err != nil || got == nil {
		t.Fatalf("get: %v, %v", got, err)
	}
	if got.QuotaBytes != r.QuotaBytes || got.Retention != r.Retention {
		t.Fatalf("got %+v", got)
	}
	for sealed, want := range map[string]string{got.SealedRestPassword: "rest-plaintext", got.SealedRepoPassword: "repo-plaintext"} {
		if strings.Contains(sealed, want) {
			t.Fatalf("stored in the clear: %q", sealed)
		}
		if plain, err := sealer.Open(sealed); err != nil || plain != want {
			t.Fatalf("open = %q, %v", plain, err)
		}
	}
	data, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{rest, repo, "password", "sealed"} {
		if strings.Contains(string(data), secret) {
			t.Fatalf("JSON leaks %q: %s", secret, data)
		}
	}

	got.QuotaBytes, got.SealedRepoPassword, got.Retention = 0, "", models.BackupRetention{}
	if err := db.UpdateReceiveRepo(got); err != nil {
		t.Fatalf("update: %v", err)
	}
	byPeer, err := db.GetReceiveRepoByPeer(r.PeerID)
	if err != nil || byPeer == nil || byPeer.QuotaBytes != 0 || byPeer.SealedRepoPassword != "" ||
		byPeer.Retention != (models.BackupRetention{}) {
		t.Fatalf("after update: %+v, %v", byPeer, err)
	}
	moved := *got
	moved.RepoName = "other"
	if err := db.UpdateReceiveRepo(&moved); !errors.Is(err, database.ErrReceiveRepoNotFound) {
		t.Fatalf("rename = %v", err)
	}
	moved = *got
	moved.QuotaBytes = -1
	if err := db.UpdateReceiveRepo(&moved); !errors.Is(err, models.ErrInvalidReceiveRepo) {
		t.Fatalf("invalid update = %v", err)
	}

	if list, err := db.ListReceiveRepos(); err != nil || len(list) != 1 {
		t.Fatalf("list = %v, %v", list, err)
	}
	if err := db.DeleteReceiveRepo(r.ID); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if err := db.DeleteReceiveRepo(r.ID); !errors.Is(err, database.ErrReceiveRepoNotFound) {
		t.Fatalf("second delete = %v", err)
	}
	if got, err := db.GetReceiveRepo(r.ID); err != nil || got != nil {
		t.Fatalf("after delete: %v, %v", got, err)
	}
}

func TestReceiveRepoCreateRejects(t *testing.T) {
	db := testutil.TestDB(t)
	a := addPeer(t, db, "n1", "http://a")
	b := addPeer(t, db, "n2", "http://b")
	if err := db.CreateReceiveRepo(testReceiveRepo(a, "alpha")); err != nil {
		t.Fatal(err)
	}
	if err := db.CreateReceiveRepo(testReceiveRepo(a, "beta")); !errors.Is(err, database.ErrDuplicateName) {
		t.Fatalf("second repo for a peer = %v", err)
	}
	if err := db.CreateReceiveRepo(testReceiveRepo(b, "ALPHA")); !errors.Is(err, database.ErrDuplicateName) {
		t.Fatalf("same user name = %v", err)
	}
	if err := db.CreateReceiveRepo(testReceiveRepo(999, "gamma")); !errors.Is(err, database.ErrPeerNotFound) {
		t.Fatalf("unknown peer = %v", err)
	}

	bad := map[string]func(*models.ReceiveRepo){
		"no peer":       func(r *models.ReceiveRepo) { r.PeerID = 0 },
		"quota":         func(r *models.ReceiveRepo) { r.QuotaBytes = -1 },
		"no rest pw":    func(r *models.ReceiveRepo) { r.SealedRestPassword = "" },
		"plain rest pw": func(r *models.ReceiveRepo) { r.SealedRestPassword = "hunter2" },
		"plain repo pw": func(r *models.ReceiveRepo) { r.SealedRepoPassword = "hunter2" },
		"retention":     func(r *models.ReceiveRepo) { r.Retention.KeepDaily = -1 },
	}
	names := []string{"", ".", "..", "a..b", ".hidden", "-x", "a/b", `a\b`, "../x", "/abs",
		"a:b", "a b", "a\n", "a\x00", strings.Repeat("a", 65)}
	for _, name := range names {
		name := name
		bad["user "+name] = func(r *models.ReceiveRepo) { r.Username = name }
		bad["repo "+name] = func(r *models.ReceiveRepo) { r.RepoName = name }
	}
	for label, mutate := range bad {
		r := testReceiveRepo(b, "beta")
		mutate(r)
		if err := db.CreateReceiveRepo(r); !errors.Is(err, models.ErrInvalidReceiveRepo) {
			t.Errorf("%q: err = %v, want invalid", label, err)
		}
	}
	if err := db.CreateReceiveRepo(testReceiveRepo(b, "host-1.example_b")); err != nil {
		t.Fatalf("dotted name: %v", err)
	}
}

func TestReceiveRepoFollowsPeer(t *testing.T) {
	db := testutil.TestDB(t)

	a := addPeer(t, db, "n1", "http://a")
	if err := db.CreateReceiveRepo(testReceiveRepo(a, "alpha")); err != nil {
		t.Fatal(err)
	}
	if err := db.DeletePeer(a); err != nil {
		t.Fatal(err)
	}
	if r, err := db.GetReceiveRepoByPeer(a); err != nil || r != nil {
		t.Fatalf("repo survived its peer: %v, %v", r, err)
	}

	// Two rows that turn out to be the same node are merged; the repo
	// follows the surviving row.
	first := addPeer(t, db, "", "http://b")
	second := addPeer(t, db, "", "http://c")
	for _, id := range []int64{first, second} {
		p := &models.Peer{ID: id, NodeID: "n2", Name: "n2", Address: fmt.Sprintf("http://x%d", id), PeerSecret: "s"}
		if err := db.UpsertPeer(p); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.CreateReceiveRepo(testReceiveRepo(second, "beta")); err != nil {
		t.Fatal(err)
	}
	survivor := addPeer(t, db, "n2", "http://d")
	list, err := db.ListReceiveRepos()
	if err != nil || len(list) != 1 || list[0].PeerID != survivor {
		t.Fatalf("after merge: %+v, %v (survivor %d)", list, err, survivor)
	}
}

func TestListServedReceiveRepos(t *testing.T) {
	db := testutil.TestDB(t)
	peer := addPeer(t, db, "n1", "http://a")
	r := testReceiveRepo(peer, "alpha")
	if err := db.CreateReceiveRepo(r); err != nil {
		t.Fatal(err)
	}
	served := func(want int) {
		t.Helper()
		if list, err := db.ListServedReceiveRepos(); err != nil || len(list) != want {
			t.Fatalf("served = %+v, %v; want %d", list, err, want)
		}
	}
	served(0) // not secured
	if err := db.SetPeerPairKey(peer, "key-one"); err != nil {
		t.Fatal(err)
	}
	served(0) // password issued before securing
	r.SecretFingerprint = database.ReceiveFingerprint("key-one")
	if err := db.UpdateReceiveRepo(r); err != nil {
		t.Fatal(err)
	}
	served(1)
	if err := db.SetPeerPairKey(peer, "key-two"); err != nil {
		t.Fatal(err)
	}
	served(0)
	if list, err := db.ListReceiveRepos(); err != nil || len(list) != 1 {
		t.Fatalf("record dropped: %+v, %v", list, err)
	}
}
