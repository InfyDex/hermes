package backup

import (
	"slices"
	"sync"
	"time"

	"github.com/hermes-scheduler/hermes/internal/models"
)

// ProgressPhase is the part of a backup run that is in progress.
type ProgressPhase string

const (
	PhasePreSteps  ProgressPhase = "pre-steps"
	PhaseBackup    ProgressPhase = "backup"
	PhaseRetention ProgressPhase = "retention"
)

// progressSaveInterval is how often, at most, restic status messages
// are persisted to the run record. Phase changes are saved at once.
const progressSaveInterval = 30 * time.Second

// speedWindow is how far back bytes_done samples count towards the
// current speed.
const speedWindow = 10 * time.Second

// Progress is the live state of one running backup.
type Progress struct {
	RunID  int64         `json:"run_id"`
	PlanID int64         `json:"plan_id"`
	Phase  ProgressPhase `json:"phase"`
	// Step describes what the phase is doing, e.g. "dumping postgres".
	Step string `json:"step"`
	// Percent is 0-100. restic's total grows while it is still
	// scanning the sources, so it can go down early in a run.
	Percent    float64 `json:"percent"`
	BytesDone  int64   `json:"bytes_done"`
	BytesTotal int64   `json:"bytes_total"`
	FilesDone  int64   `json:"files_done"`
	FilesTotal int64   `json:"files_total"`
	// Speed is bytes per second over the last few seconds, 0 when
	// unknown.
	Speed float64 `json:"speed_bytes_per_sec"`
	// ETASeconds is restic's estimate, null when it gives none.
	ETASeconds   *int64    `json:"eta_seconds"`
	CurrentFiles []string  `json:"current_files"`
	StartedAt    time.Time `json:"started_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

type byteSample struct {
	at    time.Time
	bytes int64
}

type trackedRun struct {
	progress Progress
	samples  []byteSample
	savedAt  time.Time
}

// Tracker holds the progress of the runs in flight, keyed by run id.
// It is safe for concurrent use, and every method is a no-op (or finds
// nothing) on a nil Tracker.
type Tracker struct {
	mu   sync.Mutex
	runs map[int64]*trackedRun
	now  func() time.Time
}

// NewTracker returns an empty Tracker.
func NewTracker() *Tracker {
	return &Tracker{runs: make(map[int64]*trackedRun), now: time.Now}
}

// Start begins tracking a run in the given phase.
func (t *Tracker) Start(runID, planID int64, phase ProgressPhase) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now().UTC()
	t.runs[runID] = &trackedRun{progress: Progress{
		RunID:        runID,
		PlanID:       planID,
		Phase:        phase,
		CurrentFiles: []string{},
		StartedAt:    now,
		UpdatedAt:    now,
	}}
}

// SetPhase moves a tracked run to a phase and step. Speed, ETA and
// current files are cleared; the counters keep their last values.
func (t *Tracker) SetPhase(runID int64, phase ProgressPhase, step string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	run := t.runs[runID]
	if run == nil {
		return
	}
	run.samples = nil
	run.progress.Phase = phase
	run.progress.Step = step
	run.progress.Speed = 0
	run.progress.ETASeconds = nil
	run.progress.CurrentFiles = []string{}
	run.progress.UpdatedAt = t.now().UTC()
}

// Update applies one restic status message to a tracked run.
func (t *Tracker) Update(runID int64, status ResticStatus) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	run := t.runs[runID]
	if run == nil {
		return
	}
	now := t.now().UTC()
	run.samples = append(run.samples, byteSample{at: now, bytes: status.BytesDone})
	for len(run.samples) > 2 && now.Sub(run.samples[0].at) > speedWindow {
		run.samples = run.samples[1:]
	}
	p := &run.progress
	p.Speed = 0
	first := run.samples[0]
	if seconds := now.Sub(first.at).Seconds(); seconds > 0 && status.BytesDone > first.bytes {
		p.Speed = float64(status.BytesDone-first.bytes) / seconds
	}
	p.Percent = min(max(status.PercentDone*100, 0), 100)
	p.BytesDone = status.BytesDone
	p.BytesTotal = status.TotalBytes
	p.FilesDone = status.FilesDone
	p.FilesTotal = status.TotalFiles
	p.ETASeconds = status.SecondsRemaining
	p.CurrentFiles = append([]string{}, status.CurrentFiles...)
	p.UpdatedAt = now
}

// due returns the snapshot to persist, if one is due: always when
// force is set, otherwise once progressSaveInterval has passed since
// the last one. It counts as saved from here on.
func (t *Tracker) due(runID int64, force bool) (Progress, bool) {
	if t == nil {
		return Progress{}, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	run := t.runs[runID]
	if run == nil {
		return Progress{}, false
	}
	now := t.now()
	if !force && now.Sub(run.savedAt) < progressSaveInterval {
		return Progress{}, false
	}
	run.savedAt = now
	return run.snapshot(), true
}

// Get returns a copy of a tracked run's progress.
func (t *Tracker) Get(runID int64) (Progress, bool) {
	if t == nil {
		return Progress{}, false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	run := t.runs[runID]
	if run == nil {
		return Progress{}, false
	}
	return run.snapshot(), true
}

// List returns every tracked run, ordered by run id.
func (t *Tracker) List() []Progress {
	list := []Progress{}
	if t == nil {
		return list
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for _, run := range t.runs {
		list = append(list, run.snapshot())
	}
	slices.SortFunc(list, func(a, b Progress) int { return int(a.RunID - b.RunID) })
	return list
}

// Finish stops tracking a run; Get no longer finds it.
func (t *Tracker) Finish(runID int64) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	delete(t.runs, runID)
}

// snapshot copies the progress so callers share nothing with the
// Tracker.
func (r *trackedRun) snapshot() Progress {
	p := r.progress
	p.CurrentFiles = append([]string{}, p.CurrentFiles...)
	if p.ETASeconds != nil {
		eta := *p.ETASeconds
		p.ETASeconds = &eta
	}
	return p
}

// preStepLabel is the Step shown while a pre-step runs. It never
// includes the command, which may carry secrets.
func preStepLabel(step models.BackupPreStep) string {
	switch step.Type {
	case models.PreStepTypePGDumpAll:
		return "dumping postgres"
	case models.PreStepTypeMySQL:
		return "dumping mysql"
	case models.PreStepTypeMongoDump:
		return "dumping mongodb"
	default:
		return "running custom step"
	}
}
