package scheduler

// FireRestoreTest runs the restore test cron callback of a plan.
func (s *Scheduler) FireRestoreTest(planID int64) { s.fireRestoreTest(planID) }

// HasRestoreTest reports whether a plan's restore test is scheduled.
func (s *Scheduler) HasRestoreTest(planID int64) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	id, ok := s.testEntries[planID]
	return ok && s.cron.Entry(id).Valid()
}
