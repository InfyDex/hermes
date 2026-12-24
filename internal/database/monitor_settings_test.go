package database

import (
	"path/filepath"
	"reflect"
	"testing"

	"github.com/hermes-scheduler/hermes/internal/models"
)

func TestMonitorSettings(t *testing.T) {
	db, err := New(filepath.Join(t.TempDir(), "jobs.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	if got, err := db.GetMonitorSettings(models.MonitorDisk); err != nil || got != nil {
		t.Fatalf("unsaved = %+v, %v", got, err)
	}
	want := models.MonitorSettings{Check: models.MonitorBackupAge, Enabled: true, CronExpr: "@daily",
		PlanMaxAgeHours: map[int64]int{7: 24}}
	for range 2 { // the second save replaces the first
		if err := db.SaveMonitorSettings(want); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := db.GetMonitorSettings(want.Check); err != nil || !reflect.DeepEqual(*got, want) {
		t.Errorf("got %+v, %v", got, err)
	}
	if _, err := db.conn.Exec(`UPDATE monitor_settings SET settings = 'x'`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.GetMonitorSettings(want.Check); err == nil {
		t.Error("corrupt settings: no error")
	}
}
