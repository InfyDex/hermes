package web

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/hermes-scheduler/hermes/internal/backup"
	"github.com/hermes-scheduler/hermes/internal/database"
	"github.com/hermes-scheduler/hermes/internal/models"
)

// webBackupLogTailBytes bounds how much of a run's log file the run
// page shows: the last this many bytes.
const webBackupLogTailBytes = 64 << 10

// backupPlanRow is a plan plus the list page's per-plan extras: the
// destination's name, the newest run and the next scheduled run.
type backupPlanRow struct {
	models.BackupPlan
	DestinationName string
	LastRun         *models.BackupRun
	NextRun         *time.Time
	State           string
}

// backupPlanPreStepForm is one rendered pre-step row of the plan form.
// The form always renders at least three rows; a row whose type is
// blank is skipped on save.
type backupPlanPreStepForm struct {
	Type       string
	Container  string
	User       string
	OutputFile string
	Command    string
}

// backupPresetOption is one built-in exclude preset for the form's
// checkbox list.
type backupPresetOption struct {
	Name     string
	Patterns string
}

func (w *Web) backupPlansPage(wr http.ResponseWriter, r *http.Request) {
	plans, err := w.db.ListBackupPlans()
	if err != nil {
		log.Printf("web: list backup plans: %v", err)
		http.Error(wr, "failed to load backup plans", http.StatusInternalServerError)
		return
	}
	destNames := w.backupDestinationNames()
	tracked := w.trackedRuns()
	rows := make([]backupPlanRow, 0, len(plans))
	for _, plan := range plans {
		row := backupPlanRow{BackupPlan: plan, DestinationName: destNames[plan.DestinationID]}
		// Read before the run itself, so a change in between is seen
		// by the first poll.
		if live, err := w.planLive(plan.ID, tracked); err == nil {
			row.State = live.State
		}
		if runs, err := w.db.ListBackupRuns(plan.ID, 1); err == nil && len(runs) > 0 {
			row.LastRun = &runs[0]
		}
		if w.scheduler != nil {
			row.NextRun = w.scheduler.NextBackupRun(plan.ID)
		}
		rows = append(rows, row)
	}
	w.renderPage(wr, r, "backup_plans", map[string]interface{}{
		"Title":    "Backup Plans",
		"Plans":    rows,
		"Disabled": !w.backup.Enabled(),
		"Error":    r.URL.Query().Get("error"),
		"Notice":   r.URL.Query().Get("notice"),
	})
}

func (w *Web) backupPlanNewPage(wr http.ResponseWriter, r *http.Request) {
	if w.redirectBackupPlanDisabled(wr, r) {
		return
	}
	w.renderBackupPlanForm(wr, r, &models.BackupPlan{}, "", 0)
}

// redirectBackupPlanDisabled sends the form pages back to the list
// when backups are disabled: their submit would be rejected anyway.
func (w *Web) redirectBackupPlanDisabled(wr http.ResponseWriter, r *http.Request) bool {
	if w.backup.Enabled() {
		return false
	}
	http.Redirect(wr, r, "/backup-plans?error="+url.QueryEscape(backup.ErrBackupsDisabled.Error()), http.StatusSeeOther)
	return true
}

func (w *Web) backupPlanEditPage(wr http.ResponseWriter, r *http.Request) {
	if w.redirectBackupPlanDisabled(wr, r) {
		return
	}
	id, err := webParseID(r)
	if err != nil {
		http.Error(wr, "invalid id", http.StatusBadRequest)
		return
	}
	plan, err := w.db.GetBackupPlan(id)
	if err != nil {
		log.Printf("web: get backup plan %d: %v", id, err)
		http.Error(wr, "failed to load backup plan", http.StatusInternalServerError)
		return
	}
	if plan == nil {
		http.Error(wr, "not found", http.StatusNotFound)
		return
	}
	w.renderBackupPlanForm(wr, r, plan, "", 0)
}

func (w *Web) backupPlanCreate(wr http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(wr, "bad request", http.StatusBadRequest)
		return
	}
	if !w.validateBackupCSRF(wr, r) {
		return
	}
	if !w.backup.Enabled() {
		http.Redirect(wr, r, "/backup-plans?error="+url.QueryEscape(backup.ErrBackupsDisabled.Error()), http.StatusSeeOther)
		return
	}
	plan, formErr := w.backupPlanInputFromForm(r)
	if formErr != "" {
		w.renderBackupPlanForm(wr, r, plan, formErr, http.StatusBadRequest)
		return
	}
	if err := prepareBackupPlanInput(plan); err != nil {
		w.renderBackupPlanForm(wr, r, plan, err.Error(), http.StatusBadRequest)
		return
	}
	if err := w.db.CreateBackupPlan(plan); err != nil {
		if !backupPlanWebFormError(err) {
			log.Printf("web: create backup plan: %v", err)
			http.Error(wr, "failed to create backup plan", http.StatusInternalServerError)
			return
		}
		w.renderBackupPlanForm(wr, r, plan, err.Error(), backupPlanWebErrorStatus(err))
		return
	}
	w.rescheduleWebBackupPlan(plan)
	http.Redirect(wr, r, "/backup-plans?notice=Plan+created", http.StatusSeeOther)
}

func (w *Web) backupPlanUpdate(wr http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(wr, "bad request", http.StatusBadRequest)
		return
	}
	if !w.validateBackupCSRF(wr, r) {
		return
	}
	id, err := webParseID(r)
	if err != nil {
		http.Error(wr, "invalid id", http.StatusBadRequest)
		return
	}
	existing, err := w.db.GetBackupPlan(id)
	if err != nil {
		log.Printf("web: get backup plan %d: %v", id, err)
		http.Error(wr, "failed to load backup plan", http.StatusInternalServerError)
		return
	}
	if existing == nil {
		http.Error(wr, "not found", http.StatusNotFound)
		return
	}
	if !w.backup.Enabled() {
		http.Redirect(wr, r, "/backup-plans?error="+url.QueryEscape(backup.ErrBackupsDisabled.Error()), http.StatusSeeOther)
		return
	}
	plan, formErr := w.backupPlanInputFromForm(r)
	plan.ID = id
	plan.CreatedAt = existing.CreatedAt
	if formErr != "" {
		w.renderBackupPlanForm(wr, r, plan, formErr, http.StatusBadRequest)
		return
	}
	if err := prepareBackupPlanInput(plan); err != nil {
		w.renderBackupPlanForm(wr, r, plan, err.Error(), http.StatusBadRequest)
		return
	}
	if err := w.db.UpdateBackupPlan(plan); err != nil {
		if !backupPlanWebFormError(err) {
			log.Printf("web: update backup plan %d: %v", id, err)
			http.Error(wr, "failed to update backup plan", http.StatusInternalServerError)
			return
		}
		w.renderBackupPlanForm(wr, r, plan, err.Error(), backupPlanWebErrorStatus(err))
		return
	}
	w.rescheduleWebBackupPlan(plan)
	http.Redirect(wr, r, "/backup-plans?notice=Plan+updated", http.StatusSeeOther)
}

func (w *Web) backupPlanDelete(wr http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(wr, "bad request", http.StatusBadRequest)
		return
	}
	if !w.validateBackupCSRF(wr, r) {
		return
	}
	id, err := webParseID(r)
	if err != nil {
		http.Error(wr, "invalid id", http.StatusBadRequest)
		return
	}
	if err := w.db.DeleteBackupPlan(id); err != nil {
		if errors.Is(err, database.ErrPlanNotFound) {
			http.Error(wr, "not found", http.StatusNotFound)
			return
		}
		log.Printf("web: delete backup plan %d: %v", id, err)
		http.Error(wr, "failed to delete backup plan", http.StatusInternalServerError)
		return
	}
	if w.scheduler != nil {
		w.scheduler.RemoveBackupPlan(id)
	}
	http.Redirect(wr, r, "/backup-plans?notice=Plan+removed%2C+backup+data+untouched", http.StatusSeeOther)
}

// backupPlanRun starts a manual run in the background and redirects to
// the plan's run history, like a job run: the outcome lands in the
// history. A manual run ignores the plan's daily window. WithoutCancel
// keeps the run going when the client disconnects.
func (w *Web) backupPlanRun(wr http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(wr, "bad request", http.StatusBadRequest)
		return
	}
	if !w.validateBackupCSRF(wr, r) {
		return
	}
	id, err := webParseID(r)
	if err != nil {
		http.Error(wr, "invalid id", http.StatusBadRequest)
		return
	}
	plan, err := w.db.GetBackupPlan(id)
	if err != nil {
		log.Printf("web: get backup plan %d: %v", id, err)
		http.Error(wr, "failed to load backup plan", http.StatusInternalServerError)
		return
	}
	if plan == nil {
		http.Error(wr, "not found", http.StatusNotFound)
		return
	}
	if !w.backup.Enabled() {
		http.Redirect(wr, r, fmt.Sprintf("/backup-plans/%d/runs?error=%s", id, url.QueryEscape(backup.ErrBackupsDisabled.Error())), http.StatusSeeOther)
		return
	}
	ctx := context.WithoutCancel(r.Context())
	planName := plan.Name
	go func() {
		if _, err := w.backup.RunPlan(ctx, id); err != nil {
			log.Printf("backup plan %d (%s): manual run failed: %v", id, planName, err)
		}
	}()
	http.Redirect(wr, r, fmt.Sprintf("/backup-plans/%d/runs?notice=Run+started", id), http.StatusSeeOther)
}

// backupPlanRestoreTest starts a plan's restore test in the
// background, like POST /api/backups/plans/{id}/restore-test.
func (w *Web) backupPlanRestoreTest(wr http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(wr, "bad request", http.StatusBadRequest)
		return
	}
	if !w.validateBackupCSRF(wr, r) {
		return
	}
	id, err := webParseID(r)
	if err != nil {
		http.Error(wr, "invalid id", http.StatusBadRequest)
		return
	}
	plan, err := w.db.GetBackupPlan(id)
	if err != nil {
		log.Printf("web: get backup plan %d: %v", id, err)
		http.Error(wr, "failed to load backup plan", http.StatusInternalServerError)
		return
	}
	if plan == nil {
		http.Error(wr, "not found", http.StatusNotFound)
		return
	}
	planName := plan.Name
	done := func(res *models.BackupRestoreTest, err error) {
		switch {
		case err != nil:
			log.Printf("backup plan %d (%s): manual restore test failed: %v", id, planName, err)
		case res != nil:
			log.Printf("backup plan %d (%s): manual restore test: %s, %d files", id, planName, res.Status, res.Files)
		}
	}
	page := fmt.Sprintf("/backup-plans/%d/runs", id)
	err = w.backup.StartRestoreTest(context.WithoutCancel(r.Context()), id, done)
	switch {
	case errors.Is(err, backup.ErrRunAlreadyRunning):
		http.Redirect(wr, r, page+"?error="+url.QueryEscape("a restore test or backup run of this plan is already in progress"), http.StatusSeeOther)
	case errors.Is(err, backup.ErrBackupsDisabled):
		http.Redirect(wr, r, page+"?error="+url.QueryEscape(err.Error()), http.StatusSeeOther)
	case err != nil:
		log.Printf("web: start restore test of plan %d: %v", id, err)
		http.Error(wr, "failed to start restore test", http.StatusInternalServerError)
	default:
		http.Redirect(wr, r, page+"?notice=Restore+test+started", http.StatusSeeOther)
	}
}

func (w *Web) backupPlanRunsPage(wr http.ResponseWriter, r *http.Request) {
	id, err := webParseID(r)
	if err != nil {
		http.Error(wr, "invalid id", http.StatusBadRequest)
		return
	}
	plan, err := w.db.GetBackupPlan(id)
	if err != nil {
		log.Printf("web: get backup plan %d: %v", id, err)
		http.Error(wr, "failed to load backup plan", http.StatusInternalServerError)
		return
	}
	if plan == nil {
		http.Error(wr, "not found", http.StatusNotFound)
		return
	}
	// Read before the history, so a change in between is seen by the
	// first poll.
	live, err := w.planLive(id, w.trackedRuns())
	if err != nil {
		log.Printf("web: list backup runs of plan %d: %v", id, err)
		http.Error(wr, "failed to load backup runs", http.StatusInternalServerError)
		return
	}
	var runningID int64
	if live.Run != nil {
		runningID = live.Run.RunID
	}
	runs, err := w.db.ListBackupRuns(id, 50)
	if err != nil {
		log.Printf("web: list backup runs of plan %d: %v", id, err)
		http.Error(wr, "failed to load backup runs", http.StatusInternalServerError)
		return
	}
	if runs == nil {
		runs = []models.BackupRun{}
	}
	// Read before the result, so a test finishing in between shows as
	// running and the page reloads.
	testRunning := w.backup.RestoreTestRunning(id)
	restoreTest, err := w.db.LatestBackupRestoreTest(id)
	if err != nil {
		log.Printf("web: get restore test of plan %d: %v", id, err)
		http.Error(wr, "failed to load restore test", http.StatusInternalServerError)
		return
	}
	w.renderPage(wr, r, "backup_plan_runs", map[string]interface{}{
		"Title":       "Runs of " + plan.Name,
		"Plan":        plan,
		"Runs":        runs,
		"State":       live.State,
		"RunningID":   runningID,
		"RestoreTest": restoreTest,
		"TestRunning": testRunning,
		"Disabled":    !w.backup.Enabled(),
		"Error":       r.URL.Query().Get("error"),
		"Notice":      r.URL.Query().Get("notice"),
	})
}

// backupRunPage shows one run's statistics and a bounded tail of its
// log file. A run whose plan was deleted still shows its record.
func (w *Web) backupRunPage(wr http.ResponseWriter, r *http.Request) {
	id, err := webParseID(r)
	if err != nil {
		http.Error(wr, "invalid id", http.StatusBadRequest)
		return
	}
	run, err := w.db.GetBackupRun(id)
	if err != nil {
		log.Printf("web: get backup run %d: %v", id, err)
		http.Error(wr, "failed to load backup run", http.StatusInternalServerError)
		return
	}
	if run == nil {
		http.Error(wr, "not found", http.StatusNotFound)
		return
	}
	var plan *models.BackupPlan
	if plan, err = w.db.GetBackupPlan(run.PlanID); err != nil {
		log.Printf("web: get backup plan %d of run %d: %v", run.PlanID, id, err)
	}
	tail, truncated := readWebBackupLogTail(run.LogPath, webBackupLogTailBytes)
	w.renderPage(wr, r, "backup_plan_runs", map[string]interface{}{
		"Title":        fmt.Sprintf("Run #%d", run.ID),
		"Plan":         plan,
		"Run":          run,
		"LogTail":      tail,
		"LogTruncated": truncated,
		"Disabled":     !w.backup.Enabled(),
		"Error":        r.URL.Query().Get("error"),
		"Notice":       r.URL.Query().Get("notice"),
	})
}

// renderBackupPlanForm renders the create/edit form. errMsg is shown
// as an error banner and the form keeps every submitted value (the
// lesson of #13): plan holds the parsed input, including its pre-steps.
// status is the response code: 200 for the form pages, 400 or 409
// when the form is re-rendered after an error. A re-render takes the
// number fields and pre-step rows as submitted, so that text which did
// not parse and rows without a type are kept too.
func (w *Web) renderBackupPlanForm(wr http.ResponseWriter, r *http.Request, plan *models.BackupPlan, errMsg string, status int) {
	if plan == nil {
		plan = &models.BackupPlan{}
	}
	if status > 0 {
		// Headers set after WriteHeader are dropped, so set it here.
		wr.Header().Set("Content-Type", "text/html; charset=utf-8")
		wr.WriteHeader(status)
	}
	destinations, err := w.db.ListBackupDestinations()
	if err != nil {
		log.Printf("web: list backup destinations: %v", err)
	}
	numbers := backupPlanFormNumbers(plan)
	steps := backupPlanFormSteps(plan.PreSteps)
	if r.Method == http.MethodPost {
		for name := range numbers {
			numbers[name] = r.FormValue(name)
		}
		steps = padBackupPlanSteps(backupPlanStepRowsFromForm(r))
	}
	w.renderPage(wr, r, "backup_plan_form", map[string]interface{}{
		"Title":        backupPlanFormTitle(plan),
		"Plan":         plan,
		"Steps":        steps,
		"Numbers":      numbers,
		"Destinations": destinations,
		"Presets":      backupPresetOptions(),
		"Error":        errMsg,
		"Disabled":     !w.backup.Enabled(),
		"Notice":       r.URL.Query().Get("notice"),
	})
}

func backupPlanFormTitle(plan *models.BackupPlan) string {
	if plan.ID > 0 {
		return "Edit " + plan.Name
	}
	return "New Backup Plan"
}

// backupPlanFormSteps renders a plan's pre-steps as form rows: the
// stored steps plus blank rows, so the form always shows at least
// three rows and always one blank row to add another step.
func backupPlanFormSteps(stored []models.BackupPreStep) []backupPlanPreStepForm {
	rows := make([]backupPlanPreStepForm, 0, len(stored)+3)
	for _, step := range stored {
		rows = append(rows, backupPlanPreStepForm{
			Type:       step.Type,
			Container:  step.Container,
			User:       step.User,
			OutputFile: step.OutputFile,
			Command:    step.Command,
		})
	}
	return padBackupPlanSteps(rows)
}

// padBackupPlanSteps adds blank rows up to the form's minimum.
func padBackupPlanSteps(rows []backupPlanPreStepForm) []backupPlanPreStepForm {
	for len(rows) < 3 || rows[len(rows)-1].Type != "" {
		rows = append(rows, backupPlanPreStepForm{})
	}
	return rows
}

// backupPlanFormNumbers maps the form's number fields to the plan's
// values.
func backupPlanFormNumbers(plan *models.BackupPlan) map[string]string {
	return map[string]string{
		"bandwidth_up_kbps":   strconv.FormatInt(plan.BandwidthUpKbps, 10),
		"bandwidth_down_kbps": strconv.FormatInt(plan.BandwidthDownKbps, 10),
		"keep_last":           strconv.Itoa(plan.Retention.KeepLast),
		"keep_daily":          strconv.Itoa(plan.Retention.KeepDaily),
		"keep_weekly":         strconv.Itoa(plan.Retention.KeepWeekly),
		"keep_monthly":        strconv.Itoa(plan.Retention.KeepMonthly),
		"keep_yearly":         strconv.Itoa(plan.Retention.KeepYearly),
	}
}

// backupPlanInputFromForm builds a plan from the submitted form. The
// second result is a form-level error (a number that is not a number,
// a missing destination), "" when the input parsed. The returned plan
// always carries the parsed pre-steps, so a re-render keeps them.
func (w *Web) backupPlanInputFromForm(r *http.Request) (*models.BackupPlan, string) {
	plan := &models.BackupPlan{
		Name:           strings.TrimSpace(r.FormValue("name")),
		CronExpr:       strings.TrimSpace(r.FormValue("cron_expr")),
		WindowStart:    strings.TrimSpace(r.FormValue("window_start")),
		WindowEnd:      strings.TrimSpace(r.FormValue("window_end")),
		Enabled:        r.FormValue("enabled") == "on",
		RestoreTest:    r.FormValue("restore_test") == "on",
		ExcludePresets: r.Form["exclude_presets"],
		Sources:        splitBackupFormLines(r.FormValue("sources")),
		Excludes:       splitBackupFormLines(r.FormValue("excludes")),
		PreSteps:       backupPlanStepsFromForm(r),
	}
	destRaw := strings.TrimSpace(r.FormValue("destination_id"))
	if destRaw == "" {
		return plan, "a backup destination is required"
	}
	destID, err := strconv.ParseInt(destRaw, 10, 64)
	if err != nil || destID <= 0 {
		return plan, "a backup destination is required"
	}
	plan.DestinationID = destID

	numbersOK := true
	parse64 := func(form string, target *int64) {
		raw := strings.TrimSpace(r.FormValue(form))
		if raw == "" {
			return
		}
		v, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			numbersOK = false
			*target = -1
			return
		}
		*target = v
	}
	parse := func(form string, target *int) {
		raw := strings.TrimSpace(r.FormValue(form))
		if raw == "" {
			return
		}
		v, err := strconv.Atoi(raw)
		if err != nil {
			numbersOK = false
			*target = -1
			return
		}
		*target = v
	}
	parse64("bandwidth_up_kbps", &plan.BandwidthUpKbps)
	parse64("bandwidth_down_kbps", &plan.BandwidthDownKbps)
	parse("keep_last", &plan.Retention.KeepLast)
	parse("keep_daily", &plan.Retention.KeepDaily)
	parse("keep_weekly", &plan.Retention.KeepWeekly)
	parse("keep_monthly", &plan.Retention.KeepMonthly)
	parse("keep_yearly", &plan.Retention.KeepYearly)
	if !numbersOK {
		return plan, "bandwidth and retention values must be numbers"
	}
	return plan, ""
}

// backupPlanStepRowsFromForm reads every pre-step row of the form,
// blank ones included.
func backupPlanStepRowsFromForm(r *http.Request) []backupPlanPreStepForm {
	row := func(name string, i int) string {
		values := r.Form[name]
		if i < len(values) {
			return strings.TrimSpace(values[i])
		}
		return ""
	}
	rows := make([]backupPlanPreStepForm, len(r.Form["prestep_type"]))
	for i := range rows {
		rows[i] = backupPlanPreStepForm{
			Type:       row("prestep_type", i),
			Container:  row("prestep_container", i),
			User:       row("prestep_user", i),
			OutputFile: row("prestep_output", i),
			Command:    row("prestep_command", i),
		}
	}
	return rows
}

// backupPlanStepsFromForm turns the form's pre-step rows into model
// pre-steps. A row whose type is blank is skipped, so blank rows
// between filled ones are fine.
func backupPlanStepsFromForm(r *http.Request) []models.BackupPreStep {
	var steps []models.BackupPreStep
	for _, row := range backupPlanStepRowsFromForm(r) {
		if row.Type == "" {
			continue
		}
		steps = append(steps, models.BackupPreStep{
			Type:       row.Type,
			Container:  row.Container,
			User:       row.User,
			OutputFile: row.OutputFile,
			Command:    row.Command,
		})
	}
	return steps
}

func splitBackupFormLines(value string) []string {
	var lines []string
	for _, line := range strings.Split(value, "\n") {
		if trimmed := strings.TrimSpace(line); trimmed != "" {
			lines = append(lines, trimmed)
		}
	}
	return lines
}

// prepareBackupPlanInput validates a plan submitted through the web
// form: the model rules, cleaned source paths and known exclude
// presets. Every failure here is a form error, so the caller re-renders
// the form with the message.
func prepareBackupPlanInput(p *models.BackupPlan) error {
	if err := p.Validate(); err != nil {
		return err
	}
	clean, _, err := backup.ValidateSources(p.Sources)
	if err != nil {
		return err
	}
	p.Sources = clean
	if _, err := backup.ResolveExcludes(p.ExcludePresets, p.Excludes); err != nil {
		return err
	}
	return nil
}

// backupPlanWebFormError reports whether a store error is the user's
// fault and can go back on the form: a duplicate name or a destination
// that no longer exists. Anything else is a server error.
func backupPlanWebFormError(err error) bool {
	return errors.Is(err, database.ErrDuplicateName) || errors.Is(err, database.ErrDestinationNotFound)
}

// backupPlanWebErrorStatus is the status of a form re-rendered after
// a store error: 409 for a duplicate name, like the API, else 400.
func backupPlanWebErrorStatus(err error) int {
	if errors.Is(err, database.ErrDuplicateName) {
		return http.StatusConflict
	}
	return http.StatusBadRequest
}

// rescheduleWebBackupPlan re-registers a plan's cron entry after it
// was created or updated; AddBackupPlan unschedules a disabled plan.
// A failure is logged, not returned: the plan is stored and the
// schedule recovers on the next update or at startup.
func (w *Web) rescheduleWebBackupPlan(plan *models.BackupPlan) {
	if w.scheduler == nil {
		return
	}
	if err := w.scheduler.AddBackupPlan(plan); err != nil {
		log.Printf("Failed to schedule backup plan %d: %v", plan.ID, err)
	}
}

// backupDestinationNames maps destination IDs to names for the plans
// list.
func (w *Web) backupDestinationNames() map[int64]string {
	destinations, err := w.db.ListBackupDestinations()
	if err != nil {
		log.Printf("web: list backup destinations: %v", err)
		return map[int64]string{}
	}
	names := make(map[int64]string, len(destinations))
	for _, d := range destinations {
		names[d.ID] = d.Name
	}
	return names
}

// backupPresetOptions returns the built-in exclude presets in a stable
// order for the form.
func backupPresetOptions() []backupPresetOption {
	names := make([]string, 0, len(backup.ExcludePresets))
	for name := range backup.ExcludePresets {
		names = append(names, name)
	}
	sort.Strings(names)
	options := make([]backupPresetOption, 0, len(names))
	for _, name := range names {
		options = append(options, backupPresetOption{
			Name:     name,
			Patterns: strings.Join(backup.ExcludePresets[name], ", "),
		})
	}
	return options
}

// readWebBackupLogTail returns the last maxBytes of the file at path,
// like the API's run endpoint. A missing or unreadable file yields an
// empty tail: runs that never reached the restic step have no log.
func readWebBackupLogTail(path string, maxBytes int64) (string, bool) {
	if path == "" {
		return "", false
	}
	f, err := os.Open(path)
	if err != nil {
		return "", false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", false
	}
	var truncated bool
	if info.Size() > maxBytes {
		truncated = true
		if _, err := f.Seek(info.Size()-maxBytes, io.SeekStart); err != nil {
			return "", false
		}
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes))
	if err != nil {
		return "", truncated
	}
	return string(data), truncated
}
