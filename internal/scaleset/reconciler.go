package scaleset

import (
	"context"
	"errors"
	"log/slog"
	"time"
)

const defaultReconcileInterval = time.Minute

func (l *Launcher) reconcilePeriodically(ctx context.Context) {
	interval := l.opts.reconcileInterval
	if interval <= 0 {
		interval = defaultReconcileInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			reconciled, err := l.Reconcile(ctx)
			if err != nil {
				var cleanupErr runnerCleanupError
				switch {
				case ctx.Err() != nil:
				case errors.As(err, &cleanupErr):
					l.opts.Logger.Warn("periodic runner cleanup incomplete, will retry", slog.Any("error", err))
				default:
					l.opts.Logger.Error("periodic runner reconciliation failed", slog.Any("error", err))
				}
				continue
			}
			if reconciled > 0 {
				l.opts.Logger.Info("periodically reconciled runners", slog.Int("count", reconciled))
			}
		}
	}
}
