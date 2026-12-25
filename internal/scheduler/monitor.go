package scheduler

import (
	"log"
	"sync"
)

// AddMonitor schedules run under name, replacing the entry the name may
// already have; with enabled false it only unschedules. A fire is
// skipped while the previous one of the same entry is still running. An
// invalid cron expression leaves the name unscheduled.
func (s *Scheduler) AddMonitor(name, cronExpr string, enabled bool, run func()) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.removeMonitorLocked(name)
	if !enabled {
		return nil
	}
	if err := ValidateCron(cronExpr); err != nil {
		return err
	}
	var running sync.Mutex
	entryID, err := s.cron.AddFunc(cronExpr, func() {
		if !running.TryLock() {
			log.Printf("Monitor %s: still running, skipped", name)
			return
		}
		defer running.Unlock()
		run()
	})
	if err != nil {
		return err
	}
	s.monitorEntries[name] = entryID
	log.Printf("Scheduled monitor %s: %s", name, cronExpr)
	return nil
}

// RemoveMonitor unschedules a monitor.
func (s *Scheduler) RemoveMonitor(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.removeMonitorLocked(name)
}

func (s *Scheduler) removeMonitorLocked(name string) {
	if entryID, ok := s.monitorEntries[name]; ok {
		s.cron.Remove(entryID)
		delete(s.monitorEntries, name)
	}
}
