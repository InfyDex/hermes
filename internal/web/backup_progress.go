package web

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"time"

	"github.com/hermes-scheduler/hermes/internal/backup"
	"github.com/hermes-scheduler/hermes/internal/models"
)

// progressFiles bounds how many of the files being read are shown.
const progressFiles = 3

// planLive is what the plan list and run history poll for one plan.
type planLive struct {
	PlanID int64 `json:"plan_id"`
	// State changes when a run starts or finishes; the page then
	// reloads its table.
	State string       `json:"state"`
	Run   *runProgress `json:"run"`
}

// runProgress describes a running backup. Percent is null and the
// texts are empty while unknown.
type runProgress struct {
	RunID int64  `json:"run_id"`
	Label string `json:"label"`
	// Copying is set in the phase that has an ETA.
	Copying bool     `json:"copying"`
	Percent *float64 `json:"percent"`
	ETA     string   `json:"eta"`
	Speed   string   `json:"speed"`
	Files   []string `json:"files"`
}

// planLiveState combines a plan's newest run (nil if it has none) with
// the run the Tracker knows about. A run that is only recorded as
// running is shown without figures.
func planLiveState(planID int64, last *models.BackupRun, tracked []backup.Progress) planLive {
	live := planLive{PlanID: planID}
	var lastID, runID int64
	var status models.BackupRunStatus
	if last != nil {
		lastID, status = last.ID, last.Status
		if status == models.BackupRunStatusRunning {
			live.Run = &runProgress{RunID: last.ID, Label: "running", Files: []string{}}
		}
	}
	// A skipped run can be newer than the one still running.
	for _, p := range tracked {
		if p.PlanID == planID {
			live.Run, runID = describeProgress(p), p.RunID
		}
	}
	live.State = fmt.Sprintf("%d:%s:%d", lastID, status, runID)
	return live
}

func describeProgress(p backup.Progress) *runProgress {
	out := &runProgress{RunID: p.RunID, Label: p.Step, Files: []string{}}
	if out.Label == "" {
		out.Label = string(p.Phase)
	}
	// Outside the backup phase the counters are absent or left over.
	if p.Phase != backup.PhaseBackup {
		return out
	}
	out.Copying = true
	if p.BytesTotal > 0 || p.FilesTotal > 0 {
		out.Percent = &p.Percent
	}
	if p.ETASeconds != nil {
		out.ETA = formatETA(*p.ETASeconds)
	}
	if p.Speed >= 1 {
		out.Speed = formatBytes(int64(p.Speed)) + "/s"
	}
	out.Files = append(out.Files, p.CurrentFiles[:min(len(p.CurrentFiles), progressFiles)]...)
	return out
}

// formatETA shows the two largest units of a number of seconds.
func formatETA(seconds int64) string {
	d := time.Duration(max(seconds, 0)) * time.Second
	days, hours := int64(d/(24*time.Hour)), int64(d/time.Hour)%24
	minutes, secs := int64(d/time.Minute)%60, int64(d/time.Second)%60
	switch {
	case days > 0:
		return fmt.Sprintf("%dd %dh", days, hours)
	case hours > 0:
		return fmt.Sprintf("%dh %dm", hours, minutes)
	case minutes > 0:
		return fmt.Sprintf("%dm %ds", minutes, secs)
	default:
		return fmt.Sprintf("%ds", secs)
	}
}

// planLive reads the live state of one plan.
func (w *Web) planLive(planID int64, tracked []backup.Progress) (planLive, error) {
	runs, err := w.db.ListBackupRuns(planID, 1)
	if err != nil {
		return planLive{}, err
	}
	var last *models.BackupRun
	if len(runs) > 0 {
		last = &runs[0]
	}
	return planLiveState(planID, last, tracked), nil
}

// trackedRuns is the progress of the runs in flight.
func (w *Web) trackedRuns() []backup.Progress {
	if w.backup == nil {
		return nil
	}
	return w.backup.Progress().List()
}

// backupProgress is what the plan list and run history pages poll.
func (w *Web) backupProgress(wr http.ResponseWriter, r *http.Request) {
	plans, err := w.db.ListBackupPlans()
	if err != nil {
		log.Printf("web: list backup plans: %v", err)
		http.Error(wr, "failed to load backup plans", http.StatusInternalServerError)
		return
	}
	tracked := w.trackedRuns()
	out := make([]planLive, 0, len(plans))
	for _, plan := range plans {
		live, err := w.planLive(plan.ID, tracked)
		if err != nil {
			log.Printf("web: list backup runs of plan %d: %v", plan.ID, err)
			http.Error(wr, "failed to load backup runs", http.StatusInternalServerError)
			return
		}
		out = append(out, live)
	}
	wr.Header().Set("Content-Type", "application/json")
	wr.Header().Set("Cache-Control", "no-store")
	if err := json.NewEncoder(wr).Encode(out); err != nil {
		log.Printf("web: backup progress: %v", err)
	}
}
