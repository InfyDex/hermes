// Package monitor turns health check results into alerts. An alert is
// sent when the level of a result changes, including the recovery back
// to ok, and not on every evaluation.
package monitor

import (
	"context"
	"errors"
	"fmt"
	"sync"
)

// Level is the severity of a check result.
type Level string

const (
	OK   Level = "ok"
	Warn Level = "warn"
	Crit Level = "crit"
)

// Result is the state of one monitored thing.
type Result struct {
	Key     string // stable identity under which the alert state is kept
	Name    string // human readable subject, used in the alert title
	Level   Level
	Message string // must not contain secrets
}

// Check produces the current results of one monitor.
type Check interface {
	Run(ctx context.Context) ([]Result, error)
}

// Store persists the alert state. An unknown key has the level "".
type Store interface {
	MonitorState(key string) (level string, pending bool, err error)
	SetMonitorState(key, level string, pending bool) error
}

// Alerter delivers alerts; level is a web notification level.
type Alerter interface {
	// Record adds the alert to the web notifications.
	Record(level, title, message string) error
	// Deliver sends the alert to the external channels.
	Deliver(level, title, message string) error
}

// Manager compares results with the stored state.
type Manager struct {
	store   Store
	alerter Alerter
	mu      sync.Mutex
}

// New returns a Manager.
func New(store Store, alerter Alerter) *Manager {
	return &Manager{store: store, alerter: alerter}
}

// Report alerts if the level of r differs from the stored one. A failed
// external delivery is retried by the next Report of the same level,
// without recording the web notification again.
func (m *Manager) Report(r Result) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	stored, pending, err := m.store.MonitorState(r.Key)
	if err != nil {
		return fmt.Errorf("monitor: read state of %q: %w", r.Key, err)
	}
	previous := Level(stored)
	if previous == "" {
		previous = OK
	}
	changed := r.Level != previous
	if !changed && !pending {
		return nil
	}

	level, label := "success", "RECOVERED"
	switch r.Level {
	case Warn:
		level, label = "warning", "WARNING"
	case Crit:
		level, label = "error", "CRITICAL"
	}
	title := label + ": " + r.Name

	if changed {
		if err := m.alerter.Record(level, title, r.Message); err != nil {
			return fmt.Errorf("monitor: record alert %q: %w", r.Key, err)
		}
	}
	deliverErr := m.alerter.Deliver(level, title, r.Message)
	if err := m.store.SetMonitorState(r.Key, string(r.Level), deliverErr != nil); err != nil {
		return fmt.Errorf("monitor: save state of %q: %w", r.Key, err)
	}
	if deliverErr != nil {
		return fmt.Errorf("monitor: deliver alert %q: %w", r.Key, deliverErr)
	}
	return nil
}

// Evaluate runs a check and reports its results. An error on one result
// does not stop the others.
func (m *Manager) Evaluate(ctx context.Context, check Check) error {
	results, err := check.Run(ctx)
	errs := []error{err}
	for _, r := range results {
		errs = append(errs, m.Report(r))
	}
	return errors.Join(errs...)
}
