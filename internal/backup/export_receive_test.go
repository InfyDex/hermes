package backup

// SetLockWait shortens the wait for a locked repository in tests.
func SetLockWait(d string) (restore func()) {
	old := lockWait
	lockWait = d
	return func() { lockWait = old }
}
