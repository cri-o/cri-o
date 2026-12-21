//go:build !linux

package server

import "context"

// Host observation is Linux-only; signal-driven admission closure is portable.
func (n *shutdownNotifier) run(ctx context.Context) {
	<-ctx.Done()
}
