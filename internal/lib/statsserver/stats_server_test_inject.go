//go:build test

// All *_inject.go files are meant to be used by tests only. Purpose of this
// files is to provide a way to inject mocked data into the current setup.

package statsserver

// LockStats takes the stats server lock, as a running stats collection does,
// and returns the function releasing it.
func (ss *StatsServer) LockStats() (unlock func()) {
	ss.mutex.Lock()

	return ss.mutex.Unlock
}
