package database

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/hermes-scheduler/hermes/internal/models"
)

func TestDiskSamples(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.db")
	db, err := New(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_000_000, 0).UTC()
	for _, s := range []models.DiskSample{
		{Path: "/a", TakenAt: now, Used: 2, Avail: 8},
		{Path: "/a", TakenAt: now.Add(-time.Hour), Used: 1, Avail: 9},
		{Path: "/b", TakenAt: now, Used: 5, Avail: 5},
	} {
		if err := db.AddDiskSample(s); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	// The migration runs again on an existing database.
	db, err = New(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	got, err := db.ListDiskSamples("/a", now.Add(-2*time.Hour))
	if err != nil || len(got) != 2 || got[0].Used != 1 || got[1].Avail != 8 || !got[1].TakenAt.Equal(now) {
		t.Fatalf("samples = %+v, %v", got, err)
	}
	if err := db.DeleteDiskSamplesBefore(now); err != nil {
		t.Fatal(err)
	}
	got, err = db.ListDiskSamples("/a", time.Unix(0, 0))
	if err != nil || len(got) != 1 {
		t.Fatalf("after delete = %+v, %v", got, err)
	}
}
