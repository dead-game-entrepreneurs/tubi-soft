package lobby

import (
	"context"
	"time"
)

// SyncDedicated refreshes the dedicated-server room from Options.Dedicated. Call with
// Runtime.Mu held; lookups sync on their own (docs/services/lobby.md#rooms).
func (l *Service) SyncDedicated() { l.syncDedicated() }

// HasDedicated reports whether the title polls a dedicated server.
func (l *Service) HasDedicated() bool { return l.opts.Dedicated != nil }

// PollDedicated syncs the dedicated room every interval until ctx ends; it returns at once
// for titles without a dedicated-server provider.
func (l *Service) PollDedicated(ctx context.Context, interval time.Duration) {
	if !l.HasDedicated() {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		l.rt.Mu.Lock()
		l.syncDedicated()
		l.rt.Mu.Unlock()
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
