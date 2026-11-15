package ws

import (
	"context"
	"time"
)

const turnTimerRecoveryPageSize = 100

// RunRecovery restores timers independently of WebSocket connections. Repeating
// the persisted snapshot also retries timers whose previous attempt failed.
func (m *turnTimerManager) RunRecovery(ctx context.Context, interval time.Duration) {
	m.mu.Lock()
	if m.stopped {
		m.mu.Unlock()
		return
	}
	m.workers.Add(1)
	m.mu.Unlock()
	defer m.workers.Done()

	recoveryCtx, cancel := context.WithCancel(m.ctx)
	defer cancel()
	stopParent := context.AfterFunc(ctx, cancel)
	defer stopParent()

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		m.recoverTimers(recoveryCtx)
		select {
		case <-recoveryCtx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (m *turnTimerManager) recoverTimers(ctx context.Context) {
	afterID := ""
	for ctx.Err() == nil {
		queryCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		matches, err := m.service.ListActiveTurnTimers(queryCtx, afterID, turnTimerRecoveryPageSize)
		cancel()
		if err != nil {
			if ctx.Err() == nil {
				m.logger.With("error", err).Warnf("restore turn timers from PostgreSQL failed")
			}
			return
		}
		for i := range matches {
			if ctx.Err() != nil {
				return
			}
			m.Schedule(&matches[i])
		}
		if len(matches) < turnTimerRecoveryPageSize {
			return
		}
		afterID = matches[len(matches)-1].ID
	}
}
