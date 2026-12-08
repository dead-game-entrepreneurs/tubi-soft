package lobby

import (
	"context"
	"time"
)

// SyncDedicated refreshes the dedicated-server room from Options.Dedicated.
// Call with Runtime.Mu held. Lookups sync on their own; PollDedicated also
// syncs on a timer so a stopped server's room disappears (and its members
// are told) even when no client asks.
func (l *Service) SyncDedicated() { l.syncDedicated() }

// HasDedicated reports whether the title polls a dedicated server.
func (l *Service) HasDedicated() bool { return l.opts.Dedicated != nil }

// PollDedicated syncs the dedicated room every interval until ctx ends, as
// the Python service's worker watcher did. It returns at once for titles
// without a dedicated-server provider.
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
