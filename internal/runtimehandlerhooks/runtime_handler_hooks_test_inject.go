//go:build test

// All *_inject.go files are meant to be used by tests only. Purpose of this
// files is to provide a way to inject mocked data into the current setup.

package runtimehandlerhooks

// SetHighPerformanceHooks sets the hooks returned for high-performance
// sandboxes.
func (hr *HooksRetriever) SetHighPerformanceHooks(hooks RuntimeHandlerHooks) {
	hr.highPerformanceHooks = hooks
}
