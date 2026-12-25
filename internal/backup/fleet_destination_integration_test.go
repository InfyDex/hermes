package backup_test

// End-to-end test of a fleet destination against real restic and
// rest-server binaries; it skips without them and only uses loopback.

import (
	"bytes"
	"context"
	"crypto/rand"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/hermes-scheduler/hermes/internal/backup"
	"github.com/hermes-scheduler/hermes/internal/models"
	"github.com/hermes-scheduler/hermes/internal/testutil"
)

// localPeer provisions from a receiving node in the same process.
type localPeer struct {
	provisioner *backup.Provisioner
	peer        models.Peer
}

func (p localPeer) ProvisionReceiveRepo(_ context.Context, _ int64, shared *string) (*backup.ReceiveGrant, error) {
	return p.provisioner.Provision(p.peer, shared)
}

func TestIntegrationFleetDestinationOverQuota(t *testing.T) {
	restServer := os.Getenv("HERMES_TEST_RESTSERVER_BIN")
	if restServer == "" {
		var err error
		if restServer, err = exec.LookPath("rest-server"); err != nil {
			t.Skip("rest-server not installed (set HERMES_TEST_RESTSERVER_BIN)")
		}
	}
	restic := realResticBin(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	captureLog(t)

	// The receiving node.
	receiver := testutil.TestDB(t)
	if err := receiver.SetReceiveEnabled(true); err != nil {
		t.Fatal(err)
	}
	peer := &models.Peer{NodeID: "sender", Name: "sender", Address: "http://sender", PeerSecret: "s"}
	if err := receiver.UpsertPeer(peer); err != nil {
		t.Fatal(err)
	}
	if err := receiver.SetPeerPairKey(peer.ID, "k"); err != nil {
		t.Fatal(err)
	}
	peer.PairKey = "k"
	server := newReceiveServer(t, receiver, backup.ReceiveConfig{Binary: restServer})
	mustSync(t, server)
	provisioner := &backup.Provisioner{Store: receiver, Sealer: newTestSealer(t, testKey),
		Sync: server.Sync}

	// The sending node.
	dir := t.TempDir()
	db := testutil.TestDB(t)
	svc := backup.NewServiceWithRuns(db, newTestSealer(t, testKey),
		backup.Restic{Bin: restic, CacheDir: filepath.Join(dir, "cache")},
		filepath.Join(dir, "staging"), filepath.Join(dir, "logs"), backup.PreStepExecutor{StagingBase: filepath.Join(dir, "staging"), Runner: &fakePreStepRunner{}})
	svc.Fleet = localPeer{provisioner, *peer}

	// The server must listen before it has an address to hand out.
	provisioner.BaseURL = "http://127.0.0.1:1"
	if _, err := provisioner.Provision(*peer, nil); err != nil {
		t.Fatal(err)
	}
	mustSync(t, server)
	provisioner.BaseURL = "http://" + server.Addr().String()

	d, err := svc.Create(fleetInput())
	if err != nil {
		t.Fatal(err)
	}
	if err := svc.Init(ctx, d.ID); err != nil {
		t.Fatalf("init: %v", err)
	}
	source := filepath.Join(dir, "source")
	writeFile(t, filepath.Join(source, "note.txt"), "keep me")
	plan := &models.BackupPlan{Name: "nightly", DestinationID: d.ID, Sources: []string{source},
		CronExpr: "0 30 2 * * *", Retention: models.BackupRetention{KeepLast: 1}}
	if err := db.CreateBackupPlan(plan); err != nil {
		t.Fatal(err)
	}
	first, err := svc.RunPlan(ctx, plan.ID)
	if err != nil {
		t.Fatalf("run: %v", err)
	}

	// Put the peer over its quota.
	repo, err := receiver.GetReceiveRepoByPeer(peer.ID)
	if err != nil {
		t.Fatal(err)
	}
	repo.QuotaBytes = 64
	if err := receiver.UpdateReceiveRepo(repo); err != nil {
		t.Fatal(err)
	}
	mustSync(t, server)
	if err := server.Restart(repo.Username); err != nil {
		t.Fatal(err)
	}
	restDo(t, http.DefaultClient, "HEAD", "http://"+server.Addr().String()+"/"+repo.RepoPath()+"/config",
		repo.Username, openSealed(t, repo.SealedRestPassword))
	big := make([]byte, 1<<20)
	if _, err := rand.Read(big); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(source, "big"), string(big))
	if run, err := svc.RunPlan(ctx, plan.ID); err == nil {
		t.Fatalf("backup over quota succeeded: %+v", run)
	}

	// Reading still works.
	if result, err := svc.Test(ctx, d.ID); err != nil || result.Outcome != backup.OutcomeOK {
		t.Fatalf("test: %+v, %v", result, err)
	}
	snaps, err := svc.ListSnapshots(ctx, d.ID, backup.SnapshotFilter{})
	if err != nil || len(snaps) != 1 {
		t.Fatalf("snapshots = %v, %v", snaps, err)
	}
	note := filepath.Join(source, "note.txt")
	entries, err := svc.BrowseSnapshot(ctx, d.ID, first.SnapshotID, source)
	if err != nil || len(entries) != 1 || entries[0].Path != note {
		t.Fatalf("ls = %v, %v", entries, err)
	}
	var out bytes.Buffer
	if err := svc.DumpSnapshot(ctx, d.ID, first.SnapshotID, note, false, &out); err != nil || out.String() != "keep me" {
		t.Fatalf("dump = %q, %v", out.String(), err)
	}
	svc.RestoreRoot = filepath.Join(dir, "restore")
	if _, err := svc.RestoreSnapshot(ctx, d.ID, first.SnapshotID, nil, "out"); err != nil {
		t.Fatalf("restore: %v", err)
	}
	if got := readFileOrFatal(t, filepath.Join(svc.RestoreRoot, "out", note)); got != "keep me" {
		t.Fatalf("restored %q", got)
	}
}

func openSealed(t *testing.T, sealed string) string {
	t.Helper()
	plain, err := newTestSealer(t, testKey).Open(sealed)
	if err != nil {
		t.Fatal(err)
	}
	return plain
}
