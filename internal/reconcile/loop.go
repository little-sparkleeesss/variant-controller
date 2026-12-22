package reconcile

import (
	"context"
	"log/slog"
	"time"
)

// RunLoop 按 period 周期执行刷新与 reconcile，直到 ctx 取消。
func RunLoop(ctx context.Context, refresher *Refresher, reconciler *Reconciler, period time.Duration, logger *slog.Logger) {
	if logger == nil {
		logger = slog.Default()
	}
	runOnce := func() {
		if err := refresher.Refresh(ctx); err != nil {
			// Refresh 内部已记录详细日志。
			return
		}
		if err := reconciler.ReconcileOnce(ctx); err != nil {
			logger.Error("reconcile 执行失败", "error", err)
		}
	}

	runOnce()
	ticker := time.NewTicker(period)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runOnce()
		}
	}
}
