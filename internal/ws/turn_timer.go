package ws

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	matchDTO "github.com/webmafia/tumladan/internal/match/dto"
	matchService "github.com/webmafia/tumladan/internal/match/service"
	"github.com/webmafia/tumladan/internal/model"
	"github.com/webmafia/tumladan/pkg/logger"
)

type turnTimerManager struct {
	mu      sync.Mutex
	timers  map[string]*turnTimerEntry
	service turnTimerService
	logger  logger.Logger
	ctx     context.Context
	cancel  context.CancelFunc
	stopped bool
	workers sync.WaitGroup
	onApply func(context.Context, string, *matchDTO.MatchResponse)
}

type turnTimerService interface {
	ApplyTurnTimeout(context.Context, matchDTO.ApplyTurnTimeoutRequest) (*matchDTO.MatchResponse, error)
	GetActiveByRoomID(context.Context, string) (*matchDTO.MatchResponse, error)
	ListActiveTurnTimers(context.Context, string, int) ([]matchDTO.MatchResponse, error)
}

type turnTimerEntry struct {
	timer          *time.Timer
	deadline       time.Time
	key            turnTimerKey
	version        int
	matchCreatedAt time.Time
	fired          bool
	running        bool
}

type turnTimerKey struct {
	MatchID         string
	TurnNumber      int
	CurrentPlayerID string
}

type turnTimerSnapshot struct {
	Version         int    `json:"version"`
	Phase           string `json:"phase"`
	TurnNumber      int    `json:"turnNumber"`
	TurnStartedAt   string `json:"turnStartedAt"`
	CurrentPlayerID string `json:"currentPlayerId"`
	Settings        struct {
		TurnTimeSeconds int `json:"turnTimeSeconds"`
	} `json:"settings"`
}

func newTurnTimerManager(service turnTimerService, logger logger.Logger) *turnTimerManager {
	ctx, cancel := context.WithCancel(context.Background())
	return &turnTimerManager{
		timers:  make(map[string]*turnTimerEntry),
		service: service,
		logger:  logger,
		ctx:     ctx,
		cancel:  cancel,
	}
}

func (m *turnTimerManager) SetApplyCallback(callback func(context.Context, string, *matchDTO.MatchResponse)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.onApply = callback
}

func (m *turnTimerManager) Schedule(matchState *matchDTO.MatchResponse) {
	if m == nil || matchState == nil {
		return
	}

	snapshot, ok := timeoutSnapshot(matchState)
	if !ok || snapshot.Settings.TurnTimeSeconds <= 0 {
		m.stopMatch(matchState.RoomID, matchState.ID)
		return
	}

	key := turnTimerKey{
		MatchID:         matchState.ID,
		TurnNumber:      snapshot.TurnNumber,
		CurrentPlayerID: snapshot.CurrentPlayerID,
	}
	deadline := turnDeadline(turnStartedAt(matchState.UpdatedAt, snapshot), snapshot.Settings.TurnTimeSeconds)
	matchCreatedAt, _ := time.Parse(time.RFC3339, matchState.CreatedAt)
	req := matchDTO.ApplyTurnTimeoutRequest{
		RoomID:               matchState.RoomID,
		ExpectedMatchID:      matchState.ID,
		ExpectedActorID:      snapshot.CurrentPlayerID,
		ExpectedPhase:        snapshot.Phase,
		ExpectedTurnNumber:   snapshot.TurnNumber,
		ExpectedStateVersion: snapshot.Version,
	}

	m.mu.Lock()
	if m.stopped {
		m.mu.Unlock()
		return
	}
	if existing := m.timers[matchState.RoomID]; existing != nil {
		if existing.key.MatchID != key.MatchID &&
			!existing.matchCreatedAt.IsZero() &&
			(matchCreatedAt.IsZero() || !matchCreatedAt.After(existing.matchCreatedAt)) {
			m.mu.Unlock()
			return
		}
		if existing.key.MatchID == key.MatchID && existing.version > snapshot.Version {
			m.mu.Unlock()
			return
		}
		if existing.key == key {
			deadline = existing.deadline
		}
		if existing.key == key && existing.version == snapshot.Version &&
			(existing.running || !existing.fired) {
			m.mu.Unlock()
			return
		}
		existing.timer.Stop()
	}
	duration := time.Until(deadline)
	if duration < 0 {
		duration = 0
	}
	entry := &turnTimerEntry{
		deadline:       deadline,
		key:            key,
		version:        snapshot.Version,
		matchCreatedAt: matchCreatedAt,
	}
	m.timers[matchState.RoomID] = entry
	entry.timer = time.AfterFunc(duration, func() {
		m.mu.Lock()
		if m.stopped || m.timers[req.RoomID] != entry {
			m.mu.Unlock()
			return
		}
		entry.fired = true
		entry.running = true
		m.workers.Add(1)
		m.mu.Unlock()
		defer m.workers.Done()
		defer func() {
			m.mu.Lock()
			entry.running = false
			m.mu.Unlock()
		}()
		m.applyTimeout(req)
	})
	m.mu.Unlock()
}

func (m *turnTimerManager) stopMatch(roomID, matchID string) {
	if m == nil || roomID == "" || matchID == "" {
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	entry := m.timers[roomID]
	if entry == nil || entry.key.MatchID != matchID {
		return
	}
	entry.timer.Stop()
	delete(m.timers, roomID)
}

func (m *turnTimerManager) Stop(roomID string) {
	if m == nil || roomID == "" {
		return
	}

	m.mu.Lock()
	if entry := m.timers[roomID]; entry != nil {
		entry.timer.Stop()
	}
	delete(m.timers, roomID)
	m.mu.Unlock()
}

func (m *turnTimerManager) StopAll() {
	if m == nil {
		return
	}

	m.mu.Lock()
	m.stopped = true
	if m.cancel != nil {
		m.cancel()
	}
	for roomID, entry := range m.timers {
		entry.timer.Stop()
		delete(m.timers, roomID)
	}
	m.mu.Unlock()
}

func (m *turnTimerManager) Shutdown(ctx context.Context) error {
	m.StopAll()
	done := make(chan struct{})
	go func() {
		m.workers.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *turnTimerManager) applyTimeout(req matchDTO.ApplyTurnTimeoutRequest) {
	parent := m.ctx
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, 15*time.Second)
	defer cancel()
	matchState, err := m.service.ApplyTurnTimeout(ctx, req)
	if err != nil && matchState == nil {
		if errors.Is(err, matchService.ErrMatchStateConflict) {
			currentMatch, refreshErr := m.service.GetActiveByRoomID(ctx, req.RoomID)
			if refreshErr == nil {
				m.Schedule(currentMatch)
			} else if errors.Is(refreshErr, matchService.ErrMatchNotFound) {
				m.stopMatch(req.RoomID, req.ExpectedMatchID)
			}
			return
		}
		if errors.Is(err, matchService.ErrInvalidMatchAction) ||
			errors.Is(err, matchService.ErrMatchNotFound) ||
			errors.Is(err, matchService.ErrMatchNotActive) {
			m.stopMatch(req.RoomID, req.ExpectedMatchID)
			return
		}
		if parent.Err() == nil {
			m.logger.With("roomID", req.RoomID, "error", err).Warnf("apply turn timeout failed")
		}
		return
	}
	if err != nil {
		m.logger.With("roomID", req.RoomID, "error", err).Warnf("automatic turn failed after timeout was committed")
	}

	m.mu.Lock()
	callback := m.onApply
	m.mu.Unlock()

	if callback != nil && matchState != nil && parent.Err() == nil {
		// A successful commit can outlive its request deadline. Publishing uses
		// its own bounded context while still respecting manager shutdown.
		publishCtx, publishCancel := context.WithTimeout(parent, 5*time.Second)
		defer publishCancel()
		callback(publishCtx, req.RoomID, matchState)
	}
}

func timeoutSnapshot(matchState *matchDTO.MatchResponse) (turnTimerSnapshot, bool) {
	var snapshot turnTimerSnapshot
	if matchState.Status != string(model.MatchStatusActive) {
		return snapshot, false
	}
	if err := json.Unmarshal(matchState.GameState, &snapshot); err != nil {
		return snapshot, false
	}
	if snapshot.CurrentPlayerID == "" {
		return snapshot, false
	}
	if snapshot.Phase != "place_tile" && snapshot.Phase != "place_meeple" {
		return snapshot, false
	}
	return snapshot, true
}

func turnDeadline(updatedAt string, turnTimeSeconds int) time.Time {
	duration := time.Duration(turnTimeSeconds) * time.Second
	updated, err := time.Parse(time.RFC3339, updatedAt)
	if err != nil || updated.IsZero() {
		return time.Now().Add(duration)
	}
	return updated.Add(duration)
}

func turnStartedAt(fallback string, snapshot turnTimerSnapshot) string {
	if snapshot.TurnStartedAt != "" {
		return snapshot.TurnStartedAt
	}
	return fallback
}
