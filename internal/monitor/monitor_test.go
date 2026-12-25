package monitor

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hermes-scheduler/hermes/internal/database"
	"github.com/hermes-scheduler/hermes/internal/models"
)

type fakeAlerter struct {
	recorded, delivered   []string
	recordErr, deliverErr error
}

func (f *fakeAlerter) Record(level, title, message string) error {
	if f.recordErr != nil {
		return f.recordErr
	}
	f.recorded = append(f.recorded, level+"|"+title+"|"+message)
	return nil
}

func (f *fakeAlerter) Deliver(level, title, message string) error {
	if f.deliverErr != nil {
		return f.deliverErr
	}
	f.delivered = append(f.delivered, level+"|"+title+"|"+message)
	return nil
}

func newDB(t *testing.T) *database.DB {
	t.Helper()
	db, err := database.New(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func report(t *testing.T, m *Manager, level Level) {
	t.Helper()
	if err := m.Report(Result{Key: "k", Name: "disk", Level: level, Message: "msg"}); err != nil {
		t.Fatal(err)
	}
}

func TestReportDedupAndRecovery(t *testing.T) {
	db := newDB(t)
	a := &fakeAlerter{}
	m := New(db, a)

	report(t, m, OK) // first ok is silent
	report(t, m, Warn)
	report(t, m, Warn)
	report(t, m, Crit)
	// The state survives a restart.
	m = New(db, a)
	report(t, m, Crit)
	report(t, m, OK)
	report(t, m, OK)

	want := []string{
		"warning|WARNING: disk|msg",
		"error|CRITICAL: disk|msg",
		"success|RECOVERED: disk|msg",
	}
	for name, got := range map[string][]string{"recorded": a.recorded, "delivered": a.delivered} {
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
}

func TestReportRetriesFailedDelivery(t *testing.T) {
	a := &fakeAlerter{deliverErr: errors.New("down")}
	m := New(newDB(t), a)
	r := Result{Key: "k", Name: "disk", Level: Crit}

	for i := 0; i < 2; i++ {
		if err := m.Report(r); err == nil {
			t.Fatal("want delivery error")
		}
	}
	a.deliverErr = nil
	report(t, m, Crit)
	report(t, m, Crit)

	if len(a.recorded) != 1 || len(a.delivered) != 1 {
		t.Fatalf("recorded %q, delivered %q; want one each", a.recorded, a.delivered)
	}
}

func TestReportRetriesFailedRecord(t *testing.T) {
	a := &fakeAlerter{recordErr: errors.New("db")}
	m := New(newDB(t), a)
	if err := m.Report(Result{Key: "k", Level: Warn}); err == nil {
		t.Fatal("want record error")
	}
	a.recordErr = nil
	report(t, m, Warn)
	if len(a.recorded) != 1 || len(a.delivered) != 1 {
		t.Fatalf("recorded %q, delivered %q; want one each", a.recorded, a.delivered)
	}
}

type fakeStore struct{ getErr, setErr error }

func (s fakeStore) MonitorState(string) (string, bool, error)  { return "", false, s.getErr }
func (s fakeStore) SetMonitorState(string, string, bool) error { return s.setErr }

func TestReportStoreErrors(t *testing.T) {
	boom := errors.New("boom")
	for _, store := range []fakeStore{{getErr: boom}, {setErr: boom}} {
		if err := New(store, &fakeAlerter{}).Report(Result{Level: Crit}); !errors.Is(err, boom) {
			t.Errorf("Report = %v, want boom", err)
		}
	}
}

func TestBackupRunResult(t *testing.T) {
	plan := &models.BackupPlan{ID: 3, Name: "db"}
	secret := "s3cr3t"
	boom := errors.New(secret)
	cases := []struct {
		run  *models.BackupRun
		err  error
		want Level
	}{
		{nil, boom, Crit},
		{nil, nil, OK},
		{&models.BackupRun{Status: models.BackupRunStatusFailed, Error: secret}, boom, Crit},
		{&models.BackupRun{Status: models.BackupRunStatusOK, Warning: secret}, nil, Warn},
		{&models.BackupRun{Status: models.BackupRunStatusOK}, nil, OK},
	}
	for i, c := range cases {
		r := BackupRunResult(plan, c.run, c.err)
		if r.Level != c.want || r.Key != "backup-plan:3:run" {
			t.Errorf("case %d: %+v, want level %s", i, r, c.want)
		}
		if strings.Contains(r.Name+r.Message, secret) {
			t.Errorf("case %d leaks the secret: %+v", i, r)
		}
	}
}

type fakeBackups struct {
	plans            []models.BackupPlan
	runs             map[int64][]models.BackupRun
	plansErr, runErr error
	tests            map[int64]*models.BackupRestoreTest
	testErr          error
}

func (f fakeBackups) LatestBackupRestoreTest(id int64) (*models.BackupRestoreTest, error) {
	return f.tests[id], f.testErr
}

func TestRestoreTestAlerts(t *testing.T) {
	plan := &models.BackupPlan{ID: 7, Name: "n", Enabled: true, RestoreTest: true}
	test := func(status string) *models.BackupRestoreTest {
		return &models.BackupRestoreTest{Status: status, Error: "secret-text"}
	}
	a := &fakeAlerter{}
	m := New(newDB(t), a)
	store := fakeBackups{
		plans: []models.BackupPlan{*plan},
		tests: map[int64]*models.BackupRestoreTest{7: test(models.RestoreTestFailed)},
	}
	for i := 0; i < 2; i++ { // alerts on the change only
		if err := m.Evaluate(context.Background(), BackupRuns{Store: store}); err != nil {
			t.Fatal(err)
		}
	}
	if len(a.delivered) != 1 || strings.Contains(a.delivered[0], "secret-text") {
		t.Fatalf("delivered %q", a.delivered)
	}
	if _, report := RestoreTestResult(plan, test(models.RestoreTestSkipped), nil); report {
		t.Error("a skipped test was reported")
	}
	for _, c := range []struct {
		res  *models.BackupRestoreTest
		err  error
		want Level
	}{
		{test(models.RestoreTestOK), nil, OK},
		{test(models.RestoreTestFailed), errors.New("x"), Crit},
		{nil, errors.New("x"), Crit},
	} {
		if r, report := RestoreTestResult(plan, c.res, c.err); !report || r.Level != c.want {
			t.Errorf("result = %+v, %v; want %s", r, report, c.want)
		}
	}
	store.testErr = sql.ErrConnDone
	if err := m.Evaluate(context.Background(), BackupRuns{Store: store}); !errors.Is(err, sql.ErrConnDone) {
		t.Errorf("Evaluate = %v, want ErrConnDone", err)
	}
}

func (f fakeBackups) ListBackupPlans() ([]models.BackupPlan, error) { return f.plans, f.plansErr }
func (f fakeBackups) ListBackupRuns(id int64, _ int) ([]models.BackupRun, error) {
	return f.runs[id], f.runErr
}

func TestEvaluateBackupRuns(t *testing.T) {
	failed := models.BackupRun{Status: models.BackupRunStatusFailed}
	store := fakeBackups{
		plans: []models.BackupPlan{
			{ID: 1, Enabled: true}, {ID: 2, Enabled: true}, {ID: 3}, {ID: 4, Enabled: true},
		},
		runs: map[int64][]models.BackupRun{
			1: {{Status: models.BackupRunStatusRunning}, failed},
			2: {{Status: models.BackupRunStatusOK}, failed},
			3: {failed},
		},
	}
	a := &fakeAlerter{}
	m := New(newDB(t), a)
	if err := m.Evaluate(context.Background(), BackupRuns{Store: store}); err != nil {
		t.Fatal(err)
	}
	if len(a.delivered) != 1 {
		t.Fatalf("delivered %q, want only plan 1", a.delivered)
	}

	for _, bad := range []fakeBackups{
		{plansErr: sql.ErrConnDone},
		{plans: store.plans, runErr: sql.ErrConnDone},
	} {
		if err := m.Evaluate(context.Background(), BackupRuns{Store: bad}); !errors.Is(err, sql.ErrConnDone) {
			t.Errorf("Evaluate = %v, want ErrConnDone", err)
		}
	}
}
