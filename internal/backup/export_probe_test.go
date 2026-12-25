package backup

import "time"

// SetProbeTimeout shortens the pre-run destination check in tests.
func (s *Service) SetProbeTimeout(d time.Duration) { s.probeTimeout = d }
