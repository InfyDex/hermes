package web

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/gorilla/mux"

	"github.com/hermes-scheduler/hermes/internal/models"
	"github.com/hermes-scheduler/hermes/internal/monitor"
)

var monitorTitles = map[string]string{
	models.MonitorBackupAge:    "Backup age",
	models.MonitorDisk:         "Disk usage",
	models.MonitorDiskForecast: "Disk growth forecast",
	models.MonitorMdstat:       "RAID arrays",
	models.MonitorSmart:        "Drive health (SMART)",
}

// monitorView is one check on the monitors page. The form values are
// strings so that rejected input can be shown again as it was typed.
type monitorView struct {
	Check, Title string
	Enabled      bool
	Cron         string
	Paths        string
	WarnPercent  string
	CritPercent  string
	WarnDays     string
	MdstatPath   string
	Devices      string
	MaxAgeHours  string
	Plans        []monitorPlanView
	Error        string
	Last         *monitor.LastRun
}

type monitorPlanView struct {
	ID          int64
	Name, Hours string
}

// SetMonitors enables the monitors page. Without it the page answers
// 404.
func (w *Web) SetMonitors(s *monitor.Service) { w.monitors = s }

func (w *Web) monitorsPage(wr http.ResponseWriter, r *http.Request) {
	if w.monitors == nil {
		http.NotFound(wr, r)
		return
	}
	w.renderMonitors(wr, r, nil)
}

// renderMonitors renders all checks. A non-nil rejected view replaces
// the saved settings of its check and makes the response a 400.
func (w *Web) renderMonitors(wr http.ResponseWriter, r *http.Request, rejected *monitorView) {
	plans, err := w.db.ListBackupPlans()
	if err != nil {
		log.Printf("web: monitors: list backup plans: %v", err)
		http.Error(wr, "failed to load monitors", http.StatusInternalServerError)
		return
	}
	var views []monitorView
	for _, check := range models.MonitorChecks {
		var v monitorView
		if rejected != nil && rejected.Check == check {
			v = *rejected
		} else {
			m, err := w.monitors.Settings(check)
			if err != nil {
				log.Printf("web: monitors: %v", err)
				http.Error(wr, "failed to load monitors", http.StatusInternalServerError)
				return
			}
			v = newMonitorView(m, plans)
		}
		v.Title = monitorTitles[check]
		if last, ok := w.monitors.LastRun(check); ok {
			v.Last = &last
		}
		views = append(views, v)
	}
	if rejected != nil {
		wr.Header().Set("Content-Type", "text/html; charset=utf-8")
		wr.WriteHeader(http.StatusBadRequest)
	}
	w.renderPage(wr, r, "monitors", map[string]interface{}{
		"Title":    "Monitors",
		"Monitors": views,
		"Error":    r.URL.Query().Get("error"),
		"Notice":   r.URL.Query().Get("notice"),
	})
}

func newMonitorView(m models.MonitorSettings, plans []models.BackupPlan) monitorView {
	number := func(n int) string {
		if n == 0 {
			return ""
		}
		return strconv.Itoa(n)
	}
	v := monitorView{
		Check:       m.Check,
		Enabled:     m.Enabled,
		Cron:        m.CronExpr,
		Paths:       strings.Join(m.Paths, "\n"),
		WarnPercent: number(m.WarnPercent),
		CritPercent: number(m.CritPercent),
		WarnDays:    number(m.WarnDays),
		MdstatPath:  m.MdstatPath,
		Devices:     strings.Join(m.Devices, "\n"),
		MaxAgeHours: number(m.MaxAgeHours),
	}
	if m.Check == models.MonitorBackupAge {
		for _, p := range plans {
			v.Plans = append(v.Plans, monitorPlanView{ID: p.ID, Name: p.Name, Hours: number(m.PlanMaxAgeHours[p.ID])})
		}
	}
	return v
}

// monitorRequest checks the CSRF token and the check name of a POST.
func (w *Web) monitorRequest(wr http.ResponseWriter, r *http.Request) (string, bool) {
	if err := r.ParseForm(); err != nil {
		http.Error(wr, "bad request", http.StatusBadRequest)
		return "", false
	}
	if !w.validateBackupCSRF(wr, r) {
		return "", false
	}
	check := mux.Vars(r)["check"]
	if w.monitors == nil || !slices.Contains(models.MonitorChecks, check) {
		http.NotFound(wr, r)
		return "", false
	}
	return check, true
}

func (w *Web) monitorSave(wr http.ResponseWriter, r *http.Request) {
	check, ok := w.monitorRequest(wr, r)
	if !ok {
		return
	}
	plans, err := w.db.ListBackupPlans()
	if err != nil {
		log.Printf("web: monitors: list backup plans: %v", err)
		http.Error(wr, "failed to save settings", http.StatusInternalServerError)
		return
	}
	view, settings, err := monitorInputFromForm(r, check, plans)
	if err == nil {
		err = w.monitors.Validate(settings)
	}
	if err != nil {
		view.Error = err.Error()
		w.renderMonitors(wr, r, &view)
		return
	}
	if err := w.monitors.Save(settings); err != nil {
		log.Printf("web: save monitor %s: %v", check, err)
		http.Error(wr, "failed to save settings", http.StatusInternalServerError)
		return
	}
	http.Redirect(wr, r, "/monitors?notice="+url.QueryEscape(monitorTitles[check]+" settings saved"), http.StatusSeeOther)
}

func monitorInputFromForm(r *http.Request, check string, plans []models.BackupPlan) (monitorView, models.MonitorSettings, error) {
	field := func(name string) string { return strings.TrimSpace(r.PostFormValue(name)) }
	view := monitorView{
		Check:       check,
		Enabled:     field("enabled") != "",
		Cron:        field("cron_expr"),
		Paths:       field("paths"),
		WarnPercent: field("warn_percent"),
		CritPercent: field("crit_percent"),
		WarnDays:    field("warn_days"),
		MdstatPath:  field("mdstat_path"),
		Devices:     field("devices"),
		MaxAgeHours: field("max_age_hours"),
	}
	var errs []error
	number := func(label, value string) int {
		if value == "" {
			return 0
		}
		n, err := strconv.Atoi(value)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s must be a whole number", label))
		}
		return n
	}
	m := models.MonitorSettings{Check: check, Enabled: view.Enabled, CronExpr: view.Cron}
	switch check {
	case models.MonitorBackupAge:
		m.MaxAgeHours = number("max age", view.MaxAgeHours)
		for _, p := range plans {
			hours := field(fmt.Sprintf("plan_max_age_%d", p.ID))
			view.Plans = append(view.Plans, monitorPlanView{ID: p.ID, Name: p.Name, Hours: hours})
			if n := number("max age of "+p.Name, hours); n != 0 {
				if m.PlanMaxAgeHours == nil {
					m.PlanMaxAgeHours = map[int64]int{}
				}
				m.PlanMaxAgeHours[p.ID] = n
			}
		}
	case models.MonitorDisk:
		m.Paths = monitorLines(view.Paths)
		m.WarnPercent = number("warning percent", view.WarnPercent)
		m.CritPercent = number("critical percent", view.CritPercent)
	case models.MonitorDiskForecast:
		m.Paths = monitorLines(view.Paths)
		m.WarnDays = number("warning days", view.WarnDays)
	case models.MonitorMdstat:
		m.MdstatPath = view.MdstatPath
	case models.MonitorSmart:
		m.Devices = monitorLines(view.Devices)
	}
	return view, m, errors.Join(errs...)
}

// monitorLines returns the non-blank lines of a textarea.
func monitorLines(s string) []string {
	var out []string
	for _, line := range strings.Split(s, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, line)
		}
	}
	return out
}

func (w *Web) monitorRun(wr http.ResponseWriter, r *http.Request) {
	check, ok := w.monitorRequest(wr, r)
	if !ok {
		return
	}
	// WithoutCancel keeps the check running when the client disconnects.
	if err := w.monitors.RunNow(context.WithoutCancel(r.Context()), check); err != nil {
		log.Printf("web: run monitor %s: %v", check, err)
		http.Redirect(wr, r, "/monitors?error="+url.QueryEscape(monitorTitles[check]+" run failed, see the server log"), http.StatusSeeOther)
		return
	}
	http.Redirect(wr, r, "/monitors?notice="+url.QueryEscape(monitorTitles[check]+" check completed"), http.StatusSeeOther)
}
