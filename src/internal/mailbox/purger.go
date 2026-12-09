package mailbox

import (
	"context"
	"log/slog"
	"time"
)

// RunPurger purges expired mail bodies in every session root every interval
// until ctx is done, so bodies vanish after the grace window whether or not
// anyone checks in. Run it in its own goroutine.
func RunPurger(ctx context.Context, s MailboxStore, interval time.Duration) {
	if interval <= 0 {
		interval = time.Minute
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if n, err := s.PurgeAll(ctx); err != nil {
				slog.Warn("mailbox purger failed", "err", err)
			} else if n > 0 {
				slog.Debug("mailbox purger", "purged", n)
			}
		}
	}
}
