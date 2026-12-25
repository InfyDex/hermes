package api

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"strconv"
	"time"

	"github.com/gorilla/mux"

	"github.com/hermes-scheduler/hermes/internal/backup"
	"github.com/hermes-scheduler/hermes/internal/database"
	"github.com/hermes-scheduler/hermes/internal/models"
	"github.com/hermes-scheduler/hermes/internal/scheduler"
)

// maxBackupRunLogTailBytes bounds how much of a run's log file
// GET /backups/runs/{id} returns: the last this many bytes.
const maxBackupRunLogTailBytes = 64 << 10

// backupRunView is the JSON view of a backup run: the run record
// itself plus, while it is running, its progress.
type backupRunView struct {
	models.BackupRun
	Progress *backup.Progress `json:"progress,omitempty"`
}

// backupRunResponse is backupRunView plus a bounded tail of the run's
// log file.
type backupRunResponse struct {
	backupRunView
	LogTail      string `json:"log_tail"`
	LogTruncated bool   `json:"log_truncated"`
}

// runningBackupResponse is one entry of GET /backups/running.
type runningBackupResponse struct {
	RunID     int64            `json:"run_id"`
	PlanID    int64            `json:"plan_id"`
	PlanName  string           `json:"plan_name"`
	StartedAt time.Time        `json:"started_at"`
	Progress  *backup.Progress `json:"progress,omitempty"`
}

// RegisterBackupPlanRoutes mounts the backup plan, run and preset
// endpoints on r. The routes carry no authentication of their own;
// the caller is expected to wrap them in the admin auth middleware.
// sched re-registers a plan's cron entry when the plan is created,
// updated or deleted, so a change through the API takes effect on the
// schedule without a restart.
func RegisterBackupPlanRoutes(r *mux.Router, db *database.DB, svc *backup.Service, sched *scheduler.Scheduler) {
	h := &backupPlanHandlers{db: db, svc: svc, sched: sched}
	r.HandleFunc("/backups/plans", h.listPlans).Methods("GET")
	r.HandleFunc("/backups/plans", h.createPlan).Methods("POST")
	r.HandleFunc("/backups/presets", h.listPresets).Methods("GET")
	r.HandleFunc("/backups/plans/{id}", h.getPlan).Methods("GET")
	r.HandleFunc("/backups/plans/{id}", h.updatePlan).Methods("PUT")
	r.HandleFunc("/backups/plans/{id}", h.deletePlan).Methods("DELETE")
	r.HandleFunc("/backups/plans/{id}/run", h.runPlan).Methods("POST")
	r.HandleFunc("/backups/plans/{id}/runs", h.listRuns).Methods("GET")
	r.HandleFunc("/backups/runs/{id}", h.getRun).Methods("GET")
	r.HandleFunc("/backups/running", h.listRunning).Methods("GET")
	r.HandleFunc("/backups/plans/{id}/restore-test", h.getRestoreTest).Methods("GET")
	r.HandleFunc("/backups/plans/{id}/restore-test", h.startRestoreTest).Methods("POST")
}

// startRestoreTest runs a plan's restore test now, in the background,
// whether or not the plan opted in to the monthly one. The outcome is
// recorded like a scheduled test's and read with getRestoreTest.
func (h *backupPlanHandlers) startRestoreTest(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		jsonError(w, "invalid id", http.StatusBadRequest)
		return
	}
	plan, err := h.db.GetBackupPlan(id)
	if err != nil {
		backupPlanJSONError(w, err)
		return
	}
	if plan == nil {
		jsonError(w, "not found", http.StatusNotFound)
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
	err = h.svc.StartRestoreTest(context.WithoutCancel(r.Context()), id, done)
	switch {
	case errors.Is(err, backup.ErrRunAlreadyRunning):
		jsonError(w, "a restore test or backup run of this plan is already in progress", http.StatusConflict)
	case errors.Is(err, backup.ErrBackupsDisabled):
		jsonError(w, err.Error(), http.StatusServiceUnavailable)
	case err != nil:
		backupPlanJSONError(w, err)
	default:
		jsonResponse(w, map[string]string{"status": "started"}, http.StatusAccepted)
	}
}

// getRestoreTest returns the latest restore test of a plan.
func (h *backupPlanHandlers) getRestoreTest(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		jsonError(w, "invalid id", http.StatusBadRequest)
		return
	}
	plan, err := h.db.GetBackupPlan(id)
	if err != nil {
		backupPlanJSONError(w, err)
		return
	}
	if plan == nil {
		jsonError(w, "not found", http.StatusNotFound)
		return
	}
	test, err := h.db.LatestBackupRestoreTest(id)
	if err != nil {
		backupPlanJSONError(w, err)
		return
	}
	if test == nil {
		jsonError(w, "not found", http.StatusNotFound)
		return
	}
	jsonResponse(w, test, http.StatusOK)
}

type backupPlanHandlers struct {
	db    *database.DB
	svc   *backup.Service
	sched *scheduler.Scheduler
}

func (h *backupPlanHandlers) listPlans(w http.ResponseWriter, r *http.Request) {
	plans, err := h.db.ListBackupPlans()
	if err != nil {
		backupPlanJSONError(w, err)
		return
	}
	if plans == nil {
		plans = []models.BackupPlan{}
	}
	jsonResponse(w, plans, http.StatusOK)
}

func (h *backupPlanHandlers) createPlan(w http.ResponseWriter, r *http.Request) {
	// Fields absent from the body keep these defaults.
	in := models.BackupPlan{Enabled: true}
	if err := decodeBackupBody(w, r, &in); err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	in.ID = 0
	in.CreatedAt = time.Time{}
	in.UpdatedAt = time.Time{}
	if err := prepareBackupPlan(&in); err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := h.db.CreateBackupPlan(&in); err != nil {
		backupPlanJSONError(w, err)
		return
	}
	h.rescheduleBackupPlan(&in)
	jsonResponse(w, in, http.StatusCreated)
}

func (h *backupPlanHandlers) getPlan(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		jsonError(w, "invalid id", http.StatusBadRequest)
		return
	}
	plan, err := h.db.GetBackupPlan(id)
	if err != nil {
		backupPlanJSONError(w, err)
		return
	}
	if plan == nil {
		jsonError(w, "not found", http.StatusNotFound)
		return
	}
	jsonResponse(w, plan, http.StatusOK)
}

func (h *backupPlanHandlers) updatePlan(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		jsonError(w, "invalid id", http.StatusBadRequest)
		return
	}
	existing, err := h.db.GetBackupPlan(id)
	if err != nil {
		backupPlanJSONError(w, err)
		return
	}
	if existing == nil {
		jsonError(w, "not found", http.StatusNotFound)
		return
	}
	// A body without "enabled" keeps the current value.
	in := models.BackupPlan{Enabled: existing.Enabled}
	if err := decodeBackupBody(w, r, &in); err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	in.ID = id
	in.CreatedAt = existing.CreatedAt
	in.UpdatedAt = time.Time{}
	if err := prepareBackupPlan(&in); err != nil {
		jsonError(w, err.Error(), http.StatusBadRequest)
		return
	}
	if err := h.db.UpdateBackupPlan(&in); err != nil {
		backupPlanJSONError(w, err)
		return
	}
	h.rescheduleBackupPlan(&in)
	plan, err := h.db.GetBackupPlan(id)
	if err != nil {
		backupPlanJSONError(w, err)
		return
	}
	jsonResponse(w, plan, http.StatusOK)
}

func (h *backupPlanHandlers) deletePlan(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		jsonError(w, "invalid id", http.StatusBadRequest)
		return
	}
	if err := h.db.DeleteBackupPlan(id); err != nil {
		backupPlanJSONError(w, err)
		return
	}
	h.sched.RemoveBackupPlan(id)
	w.WriteHeader(http.StatusNoContent)
}

// runPlan starts a plan's backup in the background, like a job run:
// the response is accepted as soon as the run is under way and the
// outcome lands in the plan's run history. A manual run ignores the
// plan's daily window; a plan that already has a run in progress is
// refused by the service guard and logged. WithoutCancel keeps the run
// going when the client disconnects.
func (h *backupPlanHandlers) runPlan(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		jsonError(w, "invalid id", http.StatusBadRequest)
		return
	}
	plan, err := h.db.GetBackupPlan(id)
	if err != nil {
		backupPlanJSONError(w, err)
		return
	}
	if plan == nil {
		jsonError(w, "not found", http.StatusNotFound)
		return
	}
	if !h.svc.Enabled() {
		jsonError(w, backup.ErrBackupsDisabled.Error(), http.StatusServiceUnavailable)
		return
	}
	ctx := context.WithoutCancel(r.Context())
	planName := plan.Name
	go func() {
		if _, err := h.svc.RunPlan(ctx, id); err != nil {
			log.Printf("backup plan %d (%s): manual run failed: %v", id, planName, err)
		}
	}()
	jsonResponse(w, map[string]string{"status": "started"}, http.StatusAccepted)
}

func (h *backupPlanHandlers) listRuns(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		jsonError(w, "invalid id", http.StatusBadRequest)
		return
	}
	plan, err := h.db.GetBackupPlan(id)
	if err != nil {
		backupPlanJSONError(w, err)
		return
	}
	if plan == nil {
		jsonError(w, "not found", http.StatusNotFound)
		return
	}
	limit := 50
	if l := r.URL.Query().Get("limit"); l != "" {
		if parsed, err := strconv.Atoi(l); err == nil && parsed > 0 && parsed <= 200 {
			limit = parsed
		}
	}
	runs, err := h.db.ListBackupRuns(id, limit)
	if err != nil {
		backupPlanJSONError(w, err)
		return
	}
	views := make([]backupRunView, 0, len(runs))
	for _, run := range runs {
		views = append(views, h.runView(run))
	}
	jsonResponse(w, views, http.StatusOK)
}

// runView adds the progress of a running run. Progress is extra
// information: failing to read it is logged and leaves it out.
func (h *backupPlanHandlers) runView(run models.BackupRun) backupRunView {
	view := backupRunView{BackupRun: run}
	if run.Status != models.BackupRunStatusRunning {
		return view
	}
	progress, ok, err := h.svc.RunProgress(run.ID)
	if err != nil {
		log.Printf("backup plans api: progress of run %d: %v", run.ID, err)
	}
	if ok {
		view.Progress = &progress
	}
	return view
}

// listRunning returns every running run with its plan and progress.
func (h *backupPlanHandlers) listRunning(w http.ResponseWriter, r *http.Request) {
	runs, err := h.db.ListRunningBackupRuns()
	if err != nil {
		backupPlanJSONError(w, err)
		return
	}
	out := make([]runningBackupResponse, 0, len(runs))
	for _, run := range runs {
		plan, err := h.db.GetBackupPlan(run.PlanID)
		if err != nil {
			backupPlanJSONError(w, err)
			return
		}
		entry := runningBackupResponse{
			RunID:     run.ID,
			PlanID:    run.PlanID,
			StartedAt: run.StartedAt,
			Progress:  h.runView(run).Progress,
		}
		// The plan may have been deleted while its run was going.
		if plan != nil {
			entry.PlanName = plan.Name
		}
		out = append(out, entry)
	}
	jsonResponse(w, out, http.StatusOK)
}

func (h *backupPlanHandlers) getRun(w http.ResponseWriter, r *http.Request) {
	id, err := parseID(r)
	if err != nil {
		jsonError(w, "invalid id", http.StatusBadRequest)
		return
	}
	run, err := h.db.GetBackupRun(id)
	if err != nil {
		backupPlanJSONError(w, err)
		return
	}
	if run == nil {
		jsonError(w, "not found", http.StatusNotFound)
		return
	}
	tail, truncated := readBackupLogTail(run.LogPath, maxBackupRunLogTailBytes)
	jsonResponse(w, backupRunResponse{backupRunView: h.runView(*run), LogTail: tail, LogTruncated: truncated}, http.StatusOK)
}

// listPresets returns the built-in exclude presets and the restic
// patterns each expands to.
func (h *backupPlanHandlers) listPresets(w http.ResponseWriter, r *http.Request) {
	jsonResponse(w, backup.ExcludePresets, http.StatusOK)
}

// prepareBackupPlan validates a plan input before it is stored: the
// model rules (name, sources, cron, window, bandwidth, retention and
// pre-steps), the source paths are cleaned and deduplicated and every
// exclude preset must be one Hermes defines. All of these failures are
// client errors, so the caller maps them to 400.
func prepareBackupPlan(p *models.BackupPlan) error {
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

// rescheduleBackupPlan re-registers a plan's cron entry after it was
// created or updated; AddBackupPlan unschedules a disabled plan, so
// both directions go through it. A failure is logged, not returned:
// the plan is stored and the schedule recovers on the next update or
// at startup, like a job that fails to schedule.
func (h *backupPlanHandlers) rescheduleBackupPlan(plan *models.BackupPlan) {
	if err := h.sched.AddBackupPlan(plan); err != nil {
		log.Printf("Failed to schedule backup plan %d: %v", plan.ID, err)
	}
}

// backupPlanJSONError writes err using the plans status mapping and
// logs it when the mapping is a server error, so 500s stay traceable.
func backupPlanJSONError(w http.ResponseWriter, err error) {
	status := backupPlanErrorStatus(err)
	if status >= http.StatusInternalServerError {
		log.Printf("backup plans api error: %v", err)
	}
	jsonError(w, err.Error(), status)
}

// backupPlanErrorStatus maps the errors the plans and runs handlers
// can return onto HTTP status codes: 404 for a missing plan or run,
// 409 for a duplicate plan name, 400 for a plan that points at a
// destination that does not exist and 500 for anything else.
func backupPlanErrorStatus(err error) int {
	switch {
	case errors.Is(err, database.ErrPlanNotFound):
		return http.StatusNotFound
	case errors.Is(err, database.ErrDuplicateName):
		return http.StatusConflict
	case errors.Is(err, database.ErrDestinationNotFound):
		return http.StatusBadRequest
	default:
		return http.StatusInternalServerError
	}
}

// readBackupLogTail returns the last maxBytes of the file at path.
// The second result reports whether the file was longer, so the tail
// is truncated. A missing or unreadable file yields an empty tail:
// runs that never reached the restic step (skipped runs) have no log.
func readBackupLogTail(path string, maxBytes int64) (string, bool) {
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
