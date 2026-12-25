package web

import (
	"embed"
	"encoding/json"
	"fmt"
	"html/template"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/mux"

	"github.com/hermes-scheduler/hermes/internal/auth"
	"github.com/hermes-scheduler/hermes/internal/backup"
	"github.com/hermes-scheduler/hermes/internal/config"
	"github.com/hermes-scheduler/hermes/internal/database"
	"github.com/hermes-scheduler/hermes/internal/executor"
	"github.com/hermes-scheduler/hermes/internal/fleet"
	"github.com/hermes-scheduler/hermes/internal/models"
	"github.com/hermes-scheduler/hermes/internal/monitor"
	"github.com/hermes-scheduler/hermes/internal/scheduler"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static/*
var staticFS embed.FS

type Web struct {
	db        *database.DB
	scheduler *scheduler.Scheduler
	executor  *executor.Executor
	fleet     *fleet.Manager
	backup    *backup.Service
	monitors  *monitor.Service
	receive   *ReceiveInfo
	// receiveUsage is set together with receive.
	receiveUsage *usageCache
	templates    map[string]*template.Template
	loginTmpl    *template.Template
	session      *auth.SessionStore
	limiter      *auth.LoginRateLimiter
	authCfg      *config.AuthConfig
	serverCfg    config.ServerConfig
	trustProxy   bool
	scriptsDir   string
}

func New(db *database.DB, sched *scheduler.Scheduler, exec *executor.Executor, fleetMgr *fleet.Manager, session *auth.SessionStore, limiter *auth.LoginRateLimiter, authCfg *config.AuthConfig, serverCfg config.ServerConfig, trustProxy bool, scriptsDir string, backupSvc *backup.Service) *Web {
	w := &Web{
		db:         db,
		scheduler:  sched,
		executor:   exec,
		fleet:      fleetMgr,
		backup:     backupSvc,
		templates:  make(map[string]*template.Template),
		session:    session,
		limiter:    limiter,
		authCfg:    authCfg,
		serverCfg:  serverCfg,
		trustProxy: trustProxy,
		scriptsDir: scriptsDir,
	}
	w.loadTemplates()
	return w
}

// formatBytes formats a size with binary units.
func formatBytes(b int64) string {
	const unit = 1024
	if b < unit {
		return fmt.Sprintf("%d B", b)
	}
	div, exp := int64(unit), 0
	for n := b / unit; n >= unit; n /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(b)/float64(div), "KMGTPE"[exp])
}

func (w *Web) loadTemplates() {
	funcMap := template.FuncMap{
		"formatTime": func(t *time.Time) string {
			if t == nil {
				return "-"
			}
			return t.Local().Format("2006-01-02 15:04:05")
		},
		"formatTimeVal": func(t time.Time) string {
			if t.IsZero() {
				return "-"
			}
			return t.Local().Format("2006-01-02 15:04:05")
		},
		"statusClass": func(s *string) string {
			if s == nil {
				return ""
			}
			switch *s {
			case "success":
				return "success"
			case "failed":
				return "failed"
			case "running":
				return "running"
			case "canceled":
				return "canceled"
			default:
				return "disabled"
			}
		},
		"execStatusClass": func(s models.ExecutionStatus) string {
			switch s {
			case models.ExecStatusSuccess:
				return "success"
			case models.ExecStatusFailed:
				return "failed"
			case models.ExecStatusRunning:
				return "running"
			case models.ExecStatusCanceled:
				return "canceled"
			default:
				return "disabled"
			}
		},
		"deref": func(s *string) string {
			if s == nil {
				return ""
			}
			return *s
		},
		"duration": func(start, end time.Time) string {
			d := end.Sub(start)
			if d < time.Second {
				return fmt.Sprintf("%dms", d.Milliseconds())
			}
			if d < time.Minute {
				return fmt.Sprintf("%.1fs", d.Seconds())
			}
			return fmt.Sprintf("%dm %ds", int(d.Minutes()), int(d.Seconds())%60)
		},
		"peerStatusClass": func(s string) string {
			switch s {
			case "online":
				return "success"
			case "offline":
				return "failed"
			default:
				return "disabled"
			}
		},
		"lines": func(ss []string) string {
			return strings.Join(ss, "\n")
		},
		"inList": func(list []string, s string) bool {
			for _, item := range list {
				if item == s {
					return true
				}
			}
			return false
		},
		"formatBytes": formatBytes,
	}

	pages := []string{"dashboard", "job_form", "job_detail", "logs", "fleet", "backups", "backup_plans", "backup_plan_form", "backup_plan_runs", "backup_restore", "monitors", "receive"}
	for _, page := range pages {
		t, err := template.New("").Funcs(funcMap).ParseFS(templateFS, "templates/layout.html", "templates/backup_progress.html", "templates/"+page+".html")
		if err != nil {
			log.Fatalf("Failed to parse template %s: %v", page, err)
		}
		w.templates[page] = t
	}

	loginTmpl, err := template.ParseFS(templateFS, "templates/login.html")
	if err != nil {
		log.Fatalf("Failed to parse login template: %v", err)
	}
	w.loginTmpl = loginTmpl
}

func (w *Web) render(wr http.ResponseWriter, name string, data interface{}) {
	t, ok := w.templates[name]
	if !ok {
		http.Error(wr, "template not found", http.StatusInternalServerError)
		return
	}
	wr.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := t.ExecuteTemplate(wr, "layout", data); err != nil {
		log.Printf("Template error: %v", err)
	}
}

func (w *Web) renderPage(wr http.ResponseWriter, r *http.Request, name string, data map[string]interface{}) {
	if data == nil {
		data = map[string]interface{}{}
	}
	if session, ok := auth.SessionFromContext(r.Context()); ok {
		data["CSRFToken"] = session.CSRFToken
	}
	w.render(wr, name, data)
}

func (w *Web) renderLogin(wr http.ResponseWriter, data map[string]interface{}) {
	wr.Header().Set("Content-Type", "text/html; charset=utf-8")
	if err := w.loginTmpl.Execute(wr, data); err != nil {
		log.Printf("Login template error: %v", err)
	}
}

func (w *Web) loginPage(wr http.ResponseWriter, r *http.Request) {
	if _, ok := w.session.Get(r); ok {
		http.Redirect(wr, r, "/", http.StatusSeeOther)
		return
	}
	secure := w.session.IsSecureRequest(r)
	csrf, err := auth.SetLoginCSRF(wr, secure)
	if err != nil {
		http.Error(wr, "failed to prepare login", http.StatusInternalServerError)
		return
	}
	w.renderLogin(wr, map[string]interface{}{
		"Title":     "Sign In",
		"Next":      r.URL.Query().Get("next"),
		"Error":     "",
		"Username":  "",
		"CSRFToken": csrf,
	})
}

func (w *Web) loginSubmit(wr http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(wr, "bad request", http.StatusBadRequest)
		return
	}

	secure := w.session.IsSecureRequest(r)
	if !auth.ValidateLoginCSRF(r) {
		w.renderLoginWithCSRF(wr, r, "Invalid username or password", r.FormValue("username"), r.FormValue("next"))
		return
	}

	ip := auth.ClientIP(r, w.trustProxy)
	if !w.limiter.Allow(ip) {
		wr.WriteHeader(http.StatusTooManyRequests)
		w.renderLoginWithCSRF(wr, r, "Invalid username or password", r.FormValue("username"), r.FormValue("next"))
		return
	}

	username := r.FormValue("username")
	password := r.FormValue("password")
	remember := r.FormValue("remember") == "on"
	next := auth.SafeRedirect(r.FormValue("next"))

	if !auth.ValidCredentials(w.authCfg, username, password) {
		w.limiter.RecordFailure(ip)
		w.renderLoginWithCSRF(wr, r, "Invalid username or password", username, next)
		return
	}

	w.limiter.Reset(ip)
	auth.ClearLoginCSRF(wr, secure)
	session, err := w.session.NewSession(username, remember)
	if err != nil {
		http.Error(wr, "failed to create session", http.StatusInternalServerError)
		return
	}
	if err := w.session.Save(wr, session, w.session.IsSecureRequest(r)); err != nil {
		http.Error(wr, "failed to save session", http.StatusInternalServerError)
		return
	}
	http.Redirect(wr, r, next, http.StatusSeeOther)
}

func (w *Web) renderLoginWithCSRF(wr http.ResponseWriter, r *http.Request, errMsg, username, next string) {
	secure := w.session.IsSecureRequest(r)
	csrf, err := auth.SetLoginCSRF(wr, secure)
	if err != nil {
		http.Error(wr, "failed to prepare login", http.StatusInternalServerError)
		return
	}
	w.renderLogin(wr, map[string]interface{}{
		"Title":     "Sign In",
		"Next":      next,
		"Error":     errMsg,
		"Username":  username,
		"CSRFToken": csrf,
	})
}

func (w *Web) logout(wr http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(wr, "bad request", http.StatusBadRequest)
		return
	}
	session, ok := auth.SessionFromContext(r.Context())
	if ok && !auth.ValidateCSRF(session, r.FormValue("csrf_token")) {
		http.Error(wr, "invalid csrf token", http.StatusForbidden)
		return
	}
	w.session.Clear(wr, w.session.IsSecureRequest(r))
	http.Redirect(wr, r, "/login", http.StatusSeeOther)
}

func (w *Web) RegisterPublicRoutes(r *mux.Router) {
	r.PathPrefix("/static/").Handler(http.FileServer(http.FS(staticFS)))
	r.HandleFunc("/login", w.loginPage).Methods("GET")
	r.HandleFunc("/login", w.loginSubmit).Methods("POST")
}

func (w *Web) RegisterRoutes(r *mux.Router) {
	r.HandleFunc("/", w.dashboard).Methods("GET")
	r.HandleFunc("/jobs/new", w.newJob).Methods("GET")
	r.HandleFunc("/jobs/new", w.createJob).Methods("POST")
	r.HandleFunc("/jobs/{id}", w.jobDetail).Methods("GET")
	r.HandleFunc("/jobs/{id}/edit", w.editJob).Methods("GET")
	r.HandleFunc("/jobs/{id}/edit", w.updateJob).Methods("POST")
	r.HandleFunc("/jobs/{id}/run", w.runJob).Methods("POST")
	r.HandleFunc("/jobs/{id}/toggle", w.toggleJob).Methods("POST")
	r.HandleFunc("/jobs/{id}/delete", w.deleteJob).Methods("POST")
	r.HandleFunc("/executions/{id}/logs", w.viewLogs).Methods("GET")
	r.HandleFunc("/executions/{id}/logs/stream", w.streamExecutionLogs).Methods("GET")
	r.HandleFunc("/executions/{id}/cancel", w.cancelExecution).Methods("POST")
	r.HandleFunc("/logout", w.logout).Methods("POST")

	r.HandleFunc("/notifications", w.getNotifications).Methods("GET")
	r.HandleFunc("/notifications/read", w.markNotificationsRead).Methods("POST")

	r.HandleFunc("/fleet", w.fleetPage).Methods("GET")
	r.HandleFunc("/fleet", w.fleetUpdateLocal).Methods("POST")
	r.HandleFunc("/fleet/peers", w.fleetAddPeer).Methods("POST")
	r.HandleFunc("/fleet/peers/{id}/delete", w.fleetDeletePeer).Methods("POST")
	r.HandleFunc("/fleet/peers/{id}/secure", w.fleetSecurePeer).Methods("POST")
	r.HandleFunc("/fleet/status", w.fleetStatusJSON).Methods("GET")

	r.HandleFunc("/monitors", w.monitorsPage).Methods("GET")
	r.HandleFunc("/monitors/{check}", w.monitorSave).Methods("POST")
	r.HandleFunc("/monitors/{check}/run", w.monitorRun).Methods("POST")

	r.HandleFunc("/receive", w.receivePage).Methods("GET")
	r.HandleFunc("/receive/progress", w.receiveProgress).Methods("GET")
	r.HandleFunc("/receive/settings", w.receiveSettings).Methods("POST")
	r.HandleFunc("/receive/repos/{id}", w.receiveLimits).Methods("POST")

	r.HandleFunc("/backups", w.backupsPage).Methods("GET")
	r.HandleFunc("/backups", w.backupCreate).Methods("POST")
	r.HandleFunc("/backups/{id}/edit", w.backupEditPage).Methods("GET")
	r.HandleFunc("/backups/{id}", w.backupUpdate).Methods("POST")
	r.HandleFunc("/backups/{id}/delete", w.backupDelete).Methods("POST")
	r.HandleFunc("/backups/{id}/test", w.backupTest).Methods("POST")
	r.HandleFunc("/backups/{id}/init", w.backupInit).Methods("POST")
	r.HandleFunc("/backups/{id}/snapshots", w.backupSnapshotsPage).Methods("GET")
	r.HandleFunc("/backups/{id}/snapshots/{snap}", w.backupFilesPage).Methods("GET")
	r.HandleFunc("/backups/{id}/snapshots/{snap}/restore", w.backupRestore).Methods("POST")
	r.HandleFunc("/backups/{id}/snapshots/{snap}/download", w.backupDownload).Methods("GET")

	r.HandleFunc("/backup-plans", w.backupPlansPage).Methods("GET")
	r.HandleFunc("/backup-plans/progress", w.backupProgress).Methods("GET")
	r.HandleFunc("/backup-plans", w.backupPlanCreate).Methods("POST")
	r.HandleFunc("/backup-plans/new", w.backupPlanNewPage).Methods("GET")
	r.HandleFunc("/backup-plans/{id}/edit", w.backupPlanEditPage).Methods("GET")
	r.HandleFunc("/backup-plans/{id}", w.backupPlanUpdate).Methods("POST")
	r.HandleFunc("/backup-plans/{id}/delete", w.backupPlanDelete).Methods("POST")
	r.HandleFunc("/backup-plans/{id}/run", w.backupPlanRun).Methods("POST")
	r.HandleFunc("/backup-plans/{id}/restore-test", w.backupPlanRestoreTest).Methods("POST")
	r.HandleFunc("/backup-plans/{id}/runs", w.backupPlanRunsPage).Methods("GET")
	r.HandleFunc("/backup-runs/{id}", w.backupRunPage).Methods("GET")
}

func (w *Web) dashboard(wr http.ResponseWriter, r *http.Request) {
	jobs, err := w.db.ListJobs()
	if err != nil {
		http.Error(wr, err.Error(), http.StatusInternalServerError)
		return
	}
	for i := range jobs {
		if next := w.scheduler.NextRun(jobs[i].ID); next != nil {
			jobs[i].NextRunAt = next
		}
	}
	fleetResp, err := w.fleet.ListPeersResponse()
	if err != nil || fleetResp == nil {
		fleetResp = &models.FleetPeersResponse{Peers: []models.Peer{}}
	}
	local, _ := w.fleet.LocalSettings()
	w.renderPage(wr, r, "dashboard", map[string]interface{}{
		"Title":       "Dashboard",
		"Jobs":        jobs,
		"Fleet":       fleetResp,
		"LocalNode":   local,
		"DomainURL":   w.serverCfg.DomainURL,
		"FleetError":  r.URL.Query().Get("fleet_error"),
		"FleetNotice": r.URL.Query().Get("fleet_notice"),
	})
}

type PredefinedJobData struct {
	models.PredefinedJob
	DefaultScript string
}

func getPredefinedJobsData() map[string]PredefinedJobData {
	res := make(map[string]PredefinedJobData)
	for k, v := range models.PredefinedJobsRegistry {
		content, _ := os.ReadFile(v.ScriptPath)
		res[k] = PredefinedJobData{
			PredefinedJob: v,
			DefaultScript: string(content),
		}
	}
	return res
}

func (w *Web) renderScriptSaveError(wr http.ResponseWriter, r *http.Request, title string, job *models.Job, scriptContent string, err error) {
	wr.WriteHeader(http.StatusInternalServerError)
	w.renderPage(wr, r, "job_form", map[string]interface{}{
		"Title":              title,
		"Job":                job,
		"Error":              "Failed to save script: " + err.Error(),
		"CurrentScript":      scriptContent,
		"PredefinedJobs":     models.PredefinedJobsRegistry,
		"PredefinedJobsData": getPredefinedJobsData(),
	})
}

func (w *Web) saveJobScript(jobID int64, content string) (string, error) {
	scriptsDir := w.scriptsDir
	if err := os.MkdirAll(scriptsDir, 0700); err != nil {
		return "", err
	}

	normalizedContent := strings.ReplaceAll(content, "\r\n", "\n")
	normalizedContent = strings.ReplaceAll(normalizedContent, "\r", "\n")

	target := filepath.Join(scriptsDir, fmt.Sprintf("job_%d_script.sh", jobID))

	tmp, err := os.CreateTemp(scriptsDir, ".tmp-script-*")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	if _, err := tmp.WriteString(normalizedContent); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return "", err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return "", err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return "", err
	}
	if err := os.Chmod(tmpName, 0700); err != nil {
		os.Remove(tmpName)
		return "", err
	}
	if err := os.Rename(tmpName, target); err != nil {
		os.Remove(tmpName)
		return "", err
	}
	return target, nil
}

func (w *Web) newJob(wr http.ResponseWriter, r *http.Request) {
	w.renderPage(wr, r, "job_form", map[string]interface{}{
		"Title":              "New Job",
		"Job":                &models.Job{RunnerType: models.RunnerTypeShell, Status: models.JobStatusEnabled, EnvVars: "{}"},
		"PredefinedJobs":     models.PredefinedJobsRegistry,
		"PredefinedJobsData": getPredefinedJobsData(),
	})
}

func (w *Web) createJob(wr http.ResponseWriter, r *http.Request) {
	job := w.parseJobForm(r)
	job.ApplyPredefinedOverrides("")
	if err := scheduler.ValidateCron(job.CronExpr); err != nil {
		wr.WriteHeader(http.StatusBadRequest)
		w.renderPage(wr, r, "job_form", map[string]interface{}{
			"Title":              "New Job",
			"Job":                job,
			"Error":              fmt.Sprintf("Invalid cron expression: %s. Use 6 fields, seconds first, e.g. 0 0 2 * * * (daily 02:00)", err),
			"CurrentScript":      r.FormValue("script_content"),
			"PredefinedJobs":     models.PredefinedJobsRegistry,
			"PredefinedJobsData": getPredefinedJobsData(),
		})
		return
	}
	if job.PredefinedJobID != "" && strings.TrimSpace(r.FormValue("script_content")) == "" {
		wr.WriteHeader(http.StatusBadRequest)
		w.renderPage(wr, r, "job_form", map[string]interface{}{
			"Title":              "New Job",
			"Job":                job,
			"Error":              "Script content is required for predefined jobs. Paste your script or click 'Load default script'.",
			"CurrentScript":      r.FormValue("script_content"),
			"PredefinedJobs":     models.PredefinedJobsRegistry,
			"PredefinedJobsData": getPredefinedJobsData(),
		})
		return
	}
	if err := w.db.CreateJob(job); err != nil {
		http.Error(wr, err.Error(), http.StatusInternalServerError)
		return
	}

	if job.PredefinedJobID != "" {
		scriptContent := r.FormValue("script_content")
		path, err := w.saveJobScript(job.ID, scriptContent)
		if err != nil {
			_ = w.db.DeleteJob(job.ID)
			job.ID = 0
			w.renderScriptSaveError(wr, r, "New Job", job, scriptContent, err)
			return
		}
		job.ApplyPredefinedOverrides(path)
		if err := w.db.UpdateJob(job); err != nil {
			_ = w.db.DeleteJob(job.ID)
			job.ID = 0
			w.renderScriptSaveError(wr, r, "New Job", job, scriptContent, err)
			return
		}
	}

	if job.Status == models.JobStatusEnabled {
		w.scheduler.AddJob(job)
	}
	http.Redirect(wr, r, fmt.Sprintf("/jobs/%d", job.ID), http.StatusSeeOther)
}

func (w *Web) jobDetail(wr http.ResponseWriter, r *http.Request) {
	id, err := webParseID(r)
	if err != nil {
		http.Error(wr, "invalid id", http.StatusBadRequest)
		return
	}
	job, err := w.db.GetJob(id)
	if err != nil || job == nil {
		http.Error(wr, "not found", http.StatusNotFound)
		return
	}
	if next := w.scheduler.NextRun(job.ID); next != nil {
		job.NextRunAt = next
	}
	execs, _ := w.db.ListExecutions(job.ID, 50)
	w.renderPage(wr, r, "job_detail", map[string]interface{}{"Title": job.Name, "Job": job, "Executions": execs})
}

func (w *Web) editJob(wr http.ResponseWriter, r *http.Request) {
	id, err := webParseID(r)
	if err != nil {
		http.Error(wr, "invalid id", http.StatusBadRequest)
		return
	}
	job, err := w.db.GetJob(id)
	if err != nil || job == nil {
		http.Error(wr, "not found", http.StatusNotFound)
		return
	}

	var currentScript string
	var scriptMissing string
	if job.PredefinedJobID != "" {
		b, err := os.ReadFile(job.Command)
		if err == nil {
			currentScript = string(b)
		} else {
			scriptMissing = job.Command
		}
	}

	w.renderPage(wr, r, "job_form", map[string]interface{}{
		"Title":              "Edit " + job.Name,
		"Job":                job,
		"PredefinedJobs":     models.PredefinedJobsRegistry,
		"PredefinedJobsData": getPredefinedJobsData(),
		"CurrentScript":      currentScript,
		"ScriptMissing":      scriptMissing,
	})
}

func (w *Web) updateJob(wr http.ResponseWriter, r *http.Request) {
	id, err := webParseID(r)
	if err != nil {
		http.Error(wr, "invalid id", http.StatusBadRequest)
		return
	}
	existing, err := w.db.GetJob(id)
	if err != nil || existing == nil {
		http.Error(wr, "not found", http.StatusNotFound)
		return
	}
	job := w.parseJobForm(r)
	job.ID = id
	job.CreatedAt = existing.CreatedAt

	if err := scheduler.ValidateCron(job.CronExpr); err != nil {
		wr.WriteHeader(http.StatusBadRequest)
		w.renderPage(wr, r, "job_form", map[string]interface{}{
			"Title":              "Edit " + job.Name,
			"Job":                job,
			"Error":              fmt.Sprintf("Invalid cron expression: %s. Use 6 fields, seconds first, e.g. 0 0 2 * * * (daily 02:00)", err),
			"CurrentScript":      r.FormValue("script_content"),
			"PredefinedJobs":     models.PredefinedJobsRegistry,
			"PredefinedJobsData": getPredefinedJobsData(),
		})
		return
	}

	if job.PredefinedJobID != "" && strings.TrimSpace(r.FormValue("script_content")) == "" {
		wr.WriteHeader(http.StatusBadRequest)
		w.renderPage(wr, r, "job_form", map[string]interface{}{
			"Title":              "Edit " + job.Name,
			"Job":                job,
			"Error":              "Script content is required for predefined jobs. Paste your script or click 'Load default script'.",
			"CurrentScript":      r.FormValue("script_content"),
			"PredefinedJobs":     models.PredefinedJobsRegistry,
			"PredefinedJobsData": getPredefinedJobsData(),
		})
		return
	}

	if job.PredefinedJobID != "" {
		scriptContent := r.FormValue("script_content")
		path, err := w.saveJobScript(job.ID, scriptContent)
		if err != nil {
			w.renderScriptSaveError(wr, r, "Edit "+job.Name, job, scriptContent, err)
			return
		}
		job.ApplyPredefinedOverrides(path)
	}

	if err := w.db.UpdateJob(job); err != nil {
		http.Error(wr, err.Error(), http.StatusInternalServerError)
		return
	}
	if job.Status == models.JobStatusEnabled {
		w.scheduler.AddJob(job)
	} else {
		w.scheduler.RemoveJob(job.ID)
	}
	http.Redirect(wr, r, fmt.Sprintf("/jobs/%d", job.ID), http.StatusSeeOther)
}

func (w *Web) runJob(wr http.ResponseWriter, r *http.Request) {
	id, err := webParseID(r)
	if err != nil {
		http.Error(wr, "invalid id", http.StatusBadRequest)
		return
	}
	job, err := w.db.GetJob(id)
	if err != nil || job == nil {
		http.Error(wr, "not found", http.StatusNotFound)
		return
	}
	go w.executor.Run(job, "manual")
	http.Redirect(wr, r, fmt.Sprintf("/jobs/%d", job.ID), http.StatusSeeOther)
}

func (w *Web) toggleJob(wr http.ResponseWriter, r *http.Request) {
	id, err := webParseID(r)
	if err != nil {
		http.Error(wr, "invalid id", http.StatusBadRequest)
		return
	}
	job, err := w.db.GetJob(id)
	if err != nil || job == nil {
		http.Error(wr, "not found", http.StatusNotFound)
		return
	}

	if job.Status == models.JobStatusEnabled {
		job.Status = models.JobStatusDisabled
		w.scheduler.RemoveJob(job.ID)
	} else {
		job.Status = models.JobStatusEnabled
		w.scheduler.AddJob(job)
	}

	if err := w.db.UpdateJob(job); err != nil {
		log.Printf("Failed to update job status: %v", err)
		http.Error(wr, "failed to update job", http.StatusInternalServerError)
		return
	}

	ref := r.Header.Get("Referer")
	if ref == "" {
		ref = fmt.Sprintf("/jobs/%d", job.ID)
	}
	http.Redirect(wr, r, ref, http.StatusSeeOther)
}

func (w *Web) deleteJob(wr http.ResponseWriter, r *http.Request) {
	id, err := webParseID(r)
	if err != nil {
		http.Error(wr, "invalid id", http.StatusBadRequest)
		return
	}

	job, err := w.db.GetJob(id)
	if err != nil {
		log.Printf("Failed to get job %d: %v", id, err)
		http.Error(wr, "failed to load job", http.StatusInternalServerError)
		return
	}
	if job != nil && job.PredefinedJobID != "" {
		scriptName := fmt.Sprintf("job_%d_script.sh", id)
		scriptPath := filepath.Clean(job.Command)

		// Delete only generated predefined-job scripts to avoid removing template/builtin scripts.
		candidates := []string{
			filepath.Clean(filepath.Join(w.scriptsDir, scriptName)),
			filepath.Clean(filepath.Join("/app", "data", "scripts", scriptName)), // legacy path from prior relative-save behavior
		}

		for _, candidate := range candidates {
			if scriptPath == candidate {
				if rmErr := os.Remove(scriptPath); rmErr != nil && !os.IsNotExist(rmErr) {
					log.Printf("Failed to delete predefined script for job %d: %v", id, rmErr)
				}
				break
			}
		}
	}

	w.scheduler.RemoveJob(id)
	w.db.DeleteJob(id)
	http.Redirect(wr, r, "/", http.StatusSeeOther)
}

func (w *Web) viewLogs(wr http.ResponseWriter, r *http.Request) {
	id, err := webParseID(r)
	if err != nil {
		http.Error(wr, "invalid id", http.StatusBadRequest)
		return
	}
	exec, err := w.db.GetExecution(id)
	if err != nil || exec == nil {
		http.Error(wr, "not found", http.StatusNotFound)
		return
	}
	logs := ""
	if data, err := os.ReadFile(exec.LogPath); err == nil {
		logs = string(data)
	}
	w.renderPage(wr, r, "logs", map[string]interface{}{
		"Title": fmt.Sprintf("Execution #%d", exec.ID), "Execution": exec, "Logs": logs,
	})
}

func (w *Web) streamExecutionLogs(wr http.ResponseWriter, r *http.Request) {
	id, err := webParseID(r)
	if err != nil {
		http.Error(wr, "invalid id", http.StatusBadRequest)
		return
	}
	exec, err := w.db.GetExecution(id)
	if err != nil || exec == nil {
		http.Error(wr, "not found", http.StatusNotFound)
		return
	}
	data, err := os.ReadFile(exec.LogPath)
	if err != nil {
		http.Error(wr, "log file not found", http.StatusNotFound)
		return
	}
	wr.Header().Set("Content-Type", "text/plain; charset=utf-8")
	wr.Write(data)
}

func (w *Web) cancelExecution(wr http.ResponseWriter, r *http.Request) {
	id, err := webParseID(r)
	if err != nil {
		http.Error(wr, "invalid id", http.StatusBadRequest)
		return
	}
	w.executor.Cancel(id)
	exec, err := w.db.GetExecution(id)
	if err != nil || exec == nil {
		http.Redirect(wr, r, "/", http.StatusSeeOther)
		return
	}
	http.Redirect(wr, r, fmt.Sprintf("/jobs/%d", exec.JobID), http.StatusSeeOther)
}

func webParseID(r *http.Request) (int64, error) {
	return strconv.ParseInt(mux.Vars(r)["id"], 10, 64)
}

func (w *Web) parseJobForm(r *http.Request) *models.Job {
	r.ParseForm()
	timeout, _ := strconv.Atoi(r.FormValue("timeout"))
	envVars := r.FormValue("env_vars")
	if envVars == "" {
		envVars = "{}"
	}
	return &models.Job{PredefinedJobID: r.FormValue("predefined_job_id"), Name: r.FormValue("name"),
		Description:     r.FormValue("description"),
		CronExpr:        r.FormValue("cron_expr"),
		RunnerType:      models.RunnerType(r.FormValue("runner_type")),
		Command:         r.FormValue("command"),
		WorkingDir:      r.FormValue("working_dir"),
		EnvVars:         envVars,
		Timeout:         timeout,
		AllowParallel:   r.FormValue("allow_parallel") == "true",
		Status:          models.JobStatus(r.FormValue("status")),
		NotifyOnStart:   r.FormValue("notify_on_start") == "true",
		NotifyOnSuccess: r.FormValue("notify_on_success") == "true",
		NotifyOnFailure: r.FormValue("notify_on_failure") == "true",
		NotifyOnCancel:  r.FormValue("notify_on_cancel") == "true",
		NotifyWeb:       r.FormValue("notify_web") == "true",
		NotifyDiscord:   r.FormValue("notify_discord") == "true",
		NotifyEmail:     r.FormValue("notify_email") == "true",
	}
}

func (w *Web) getNotifications(wr http.ResponseWriter, r *http.Request) {
	notifs, err := w.db.GetUnreadNotifications()
	if err != nil {
		http.Error(wr, "Failed to get notifications", http.StatusInternalServerError)
		return
	}

	wr.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(wr).Encode(notifs); err != nil {
		http.Error(wr, "Failed to encode response", http.StatusInternalServerError)
		return
	}
}

func (w *Web) markNotificationsRead(wr http.ResponseWriter, r *http.Request) {
	if err := w.db.MarkAllNotificationsRead(); err != nil {
		http.Error(wr, "Failed to mark as read", http.StatusInternalServerError)
		return
	}
	wr.WriteHeader(http.StatusOK)
}
