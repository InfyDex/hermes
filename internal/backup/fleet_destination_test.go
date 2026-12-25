package backup_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hermes-scheduler/hermes/internal/backup"
	"github.com/hermes-scheduler/hermes/internal/models"
)

const (
	fleetRestPassword = "rest-password-secret"
	fleetRepoPassword = "repo-password-secret"
)

type provisionCall struct {
	peer   int64
	shared *string
}

type fakeFleet struct {
	calls []provisionCall
	err   error
	url   string
}

func (f *fakeFleet) ProvisionReceiveRepo(_ context.Context, peer int64, shared *string) (*backup.ReceiveGrant, error) {
	f.calls = append(f.calls, provisionCall{peer, shared})
	if f.err != nil {
		return nil, f.err
	}
	url := f.url
	if url == "" {
		url = "https://peer.example:8000/peer-abc/main"
	}
	return &backup.ReceiveGrant{URL: url, Username: "peer-abc", Password: fleetRestPassword}, nil
}

// last returns what the latest call did with the shared password.
func (f *fakeFleet) last(t *testing.T) (peer int64, shared string) {
	t.Helper()
	if len(f.calls) == 0 {
		t.Fatal("peer was not called")
	}
	c := f.calls[len(f.calls)-1]
	if c.shared == nil {
		return c.peer, "<nil>"
	}
	return c.peer, *c.shared
}

func fleetInput() backup.DestinationInput {
	return backup.DestinationInput{Name: "offsite", Type: "fleet", PeerID: 7, Password: fleetRepoPassword}
}

func TestFleetDestinationCreate(t *testing.T) {
	svc, _ := newTestService(t, newTestSealer(t, testKey), "")
	if _, err := svc.Create(fleetInput()); !errors.Is(err, backup.ErrInvalidDestination) {
		t.Fatalf("without fleet: %v", err)
	}
	peer := &fakeFleet{}
	svc.Fleet = peer
	noPeer := fleetInput()
	noPeer.PeerID = 0
	if _, err := svc.Create(noPeer); !errors.Is(err, backup.ErrInvalidDestination) {
		t.Fatalf("no peer: %v", err)
	}

	in := fleetInput()
	in.Location, in.AccessKey, in.SecretKey = "/ignored", "ignored", "ignored"
	d, err := svc.Create(in)
	if err != nil {
		t.Fatal(err)
	}
	if p, shared := peer.last(t); p != 7 || shared != "<nil>" {
		t.Fatalf("call = %d %q; sharing must default to off", p, shared)
	}
	stored, err := svc.Get(d.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Location != "rest:https://peer.example:8000/peer-abc/main/" || stored.PeerID != 7 || stored.SharePassword {
		t.Fatalf("stored = %+v", stored)
	}
	raw, _ := json.Marshal(stored)
	for _, s := range []string{fleetRestPassword, fleetRepoPassword, stored.SealedSecretKey} {
		if strings.Contains(string(raw), s) || strings.Contains(stored.SealedSecretKey+stored.SealedPassword, fleetRestPassword) {
			t.Fatalf("secret exposed: %s", raw)
		}
	}

	// One destination per peer, and names are checked before asking.
	calls := len(peer.calls)
	second := fleetInput()
	second.Name = "second"
	if _, err := svc.Create(second); !errors.Is(err, backup.ErrInvalidDestination) {
		t.Fatalf("same peer: %v", err)
	}
	second.Name, second.PeerID = "offsite", 8
	if _, err := svc.Create(second); !errors.Is(err, backup.ErrDuplicateName) {
		t.Fatalf("same name: %v", err)
	}
	if len(peer.calls) != calls {
		t.Fatal("peer asked for a rejected destination")
	}
}

func TestFleetDestinationProvisionFailure(t *testing.T) {
	svc, _ := newTestService(t, newTestSealer(t, testKey), "")
	for _, peer := range []*fakeFleet{
		{err: errors.New("peer \"b\" is unreachable")},
		{err: errors.New("receiving backups is turned off there")},
		{url: "/etc"},
		{url: "https://user:pw@peer.example/x"},
	} {
		svc.Fleet = peer
		in := fleetInput()
		in.SharePassword = true
		_, err := svc.Create(in)
		if !errors.Is(err, backup.ErrFleetProvision) {
			t.Fatalf("err = %v", err)
		}
		if strings.Contains(err.Error(), fleetRepoPassword) || strings.Contains(err.Error(), fleetRestPassword) {
			t.Fatalf("secret in error: %v", err)
		}
		if list, _ := svc.List(); len(list) != 0 {
			t.Fatalf("destination stored: %+v", list)
		}
	}
}

func TestFleetDestinationUpdateAndDelete(t *testing.T) {
	svc, _ := newTestService(t, newTestSealer(t, testKey), "")
	peer := &fakeFleet{}
	svc.Fleet = peer
	d, err := svc.Create(fleetInput())
	if err != nil {
		t.Fatal(err)
	}
	update := func(f func(*backup.DestinationInput)) *models.BackupDestination {
		t.Helper()
		in := fleetInput()
		in.Password = ""
		f(&in)
		got, err := svc.Update(d.ID, in)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}

	// A rename does not need the peer.
	peer.err = errors.New("unreachable")
	if got := update(func(in *backup.DestinationInput) { in.Name = "renamed" }); got.Location != d.Location ||
		got.SealedSecretKey != d.SealedSecretKey {
		t.Fatalf("rename changed the repository: %+v", got)
	}
	peer.err = nil

	// Opting in sends the stored password; opting out withdraws it.
	got := update(func(in *backup.DestinationInput) { in.SharePassword = true })
	if _, shared := peer.last(t); shared != fleetRepoPassword || !got.SharePassword {
		t.Fatalf("opt in sent %q", shared)
	}
	if got.SealedSecretKey != d.SealedSecretKey {
		t.Fatal("unchanged credential was resealed")
	}
	update(func(*backup.DestinationInput) {})
	if _, shared := peer.last(t); shared != "" {
		t.Fatalf("opt out sent %q", shared)
	}

	// Moving to another peer withdraws the password from the old one.
	update(func(in *backup.DestinationInput) { in.SharePassword = true })
	update(func(in *backup.DestinationInput) { in.PeerID = 9 })
	if p, shared := peer.last(t); p != 7 || shared != "" {
		t.Fatalf("old peer: %d %q", p, shared)
	}

	// Leaving the type drops the rest-server credentials.
	s3 := validS3Input()
	s3.AccessKey, s3.SecretKey = "", ""
	if _, err := svc.Update(d.ID, s3); !errors.Is(err, backup.ErrInvalidDestination) {
		t.Fatalf("fleet keys reused for s3: %v", err)
	}
	local := validLocalInput()
	got, err = svc.Update(d.ID, local)
	if err != nil {
		t.Fatal(err)
	}
	if got.SealedAccessKey != "" || got.SealedSecretKey != "" || got.PeerID != 0 {
		t.Fatalf("fleet fields kept: %+v", got)
	}

	// Delete withdraws, and an unreachable peer does not block it.
	if _, err := svc.Update(d.ID, func() backup.DestinationInput {
		in := fleetInput()
		in.SharePassword = true
		return in
	}()); err != nil {
		t.Fatal(err)
	}
	peer.err = errors.New("unreachable")
	var logs bytes.Buffer
	log.SetOutput(&logs)
	defer log.SetOutput(os.Stderr)
	if err := svc.Delete(d.ID); err != nil {
		t.Fatal(err)
	}
	if _, shared := peer.last(t); shared != "" || !strings.Contains(logs.String(), "may still hold") {
		t.Fatalf("shared = %q, log = %q", shared, logs.String())
	}
	if strings.Contains(logs.String(), fleetRepoPassword) {
		t.Fatal("secret logged")
	}
}

func TestFleetRunSkipsRetention(t *testing.T) {
	dir := t.TempDir()
	f := newRunFixture(t, dir, writeRecordingRestic(t, dir, 0))
	setResticOutput(t, dir, runSummaryLine+"\n", "leak "+fleetRestPassword)
	f.svc.Fleet = &fakeFleet{}
	d, err := f.svc.Create(fleetInput())
	if err != nil {
		t.Fatal(err)
	}
	plan := &models.BackupPlan{
		Name: "nightly", DestinationID: d.ID, Sources: []string{"/srv/data"}, CronExpr: "0 30 2 * * *",
		Retention: models.BackupRetention{KeepLast: 1},
	}
	if err := f.db.CreateBackupPlan(plan); err != nil {
		t.Fatal(err)
	}
	run, err := f.svc.RunPlan(context.Background(), plan.ID)
	if err != nil || run.Status != models.BackupRunStatusOK || run.Warning != "" {
		t.Fatalf("run = %+v, %v", run, err)
	}
	argv := readFileOrFatal(t, filepath.Join(dir, "argv"))
	if !strings.HasPrefix(argv, "backup\n--retry-lock\n13h\n") {
		t.Fatalf("backup does not wait for locks: %s", argv)
	}
	if strings.Contains(argv, "forget") || strings.Contains(argv, "prune") || strings.Contains(argv, "--no-lock") {
		t.Fatalf("argv = %s", argv)
	}
	runLog := readFileOrFatal(t, run.LogPath)
	if !strings.Contains(runLog, "skipping restic forget") || strings.Contains(runLog, fleetRestPassword) ||
		strings.Contains(runLog, fleetRepoPassword) {
		t.Fatalf("log = %s", runLog)
	}
	env := readFileOrFatal(t, filepath.Join(dir, "env"))
	for _, want := range []string{"RESTIC_REST_USERNAME=peer-abc", "RESTIC_REST_PASSWORD=" + fleetRestPassword} {
		if !strings.Contains(env, want) {
			t.Fatalf("env lacks %s", want)
		}
	}
	if strings.Contains(env, "AWS_") {
		t.Fatal("rest credentials passed as AWS keys")
	}
}

// Reading a fleet repository must not take a lock: a peer over its
// quota cannot write the lock file.
func TestFleetReadsUseNoLock(t *testing.T) {
	dir := t.TempDir()
	restic := backup.Restic{Bin: writeRecordingRestic(t, dir, 0)}
	writeFile(t, filepath.Join(dir, "record-cat"), "")
	ctx := context.Background()
	id := strings.Repeat("a", 8)
	for _, kind := range []string{"fleet", "local"} {
		repo := backup.Repo{Type: kind, Location: "x", Password: "p"}
		reads := map[string]func(){
			"cat":       func() { restic.Test(ctx, repo) },
			"snapshots": func() { setResticOutput(t, dir, "[]", ""); _, _ = restic.Snapshots(ctx, repo, backup.SnapshotFilter{}) },
			"ls":        func() { _, _ = restic.ListFiles(ctx, repo, id, "/") },
			"dump":      func() { _ = restic.Dump(ctx, repo, id, "/f", false, io.Discard) },
			"restore": func() {
				root := t.TempDir()
				_, _ = restic.Restore(ctx, repo, id, nil, filepath.Join(root, "out"), root)
			},
		}
		for name, read := range reads {
			if err := os.RemoveAll(filepath.Join(dir, "argv")); err != nil {
				t.Fatal(err)
			}
			read()
			argv := readFileOrFatal(t, filepath.Join(dir, "argv"))
			if strings.HasPrefix(argv, name+"\n--no-lock\n") != (kind == "fleet") {
				t.Errorf("%s %s argv = %q", kind, name, argv)
			}
		}
	}
}
