package ws

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	matchDTO "github.com/webmafia/tumladan/internal/match/dto"
	"github.com/webmafia/tumladan/internal/model"
	"github.com/webmafia/tumladan/pkg/logger"
)

type recoveryTestService struct {
	apply func(context.Context, matchDTO.ApplyTurnTimeoutRequest) (*matchDTO.MatchResponse, error)
	list  func(context.Context, string, int) ([]matchDTO.MatchResponse, error)
	get   func(context.Context, string) (*matchDTO.MatchResponse, error)
}

func (s recoveryTestService) ApplyTurnTimeout(ctx context.Context, req matchDTO.ApplyTurnTimeoutRequest) (*matchDTO.MatchResponse, error) {
	return s.apply(ctx, req)
}

func (s recoveryTestService) ListActiveTurnTimers(ctx context.Context, afterID string, limit int) ([]matchDTO.MatchResponse, error) {
	return s.list(ctx, afterID, limit)
}

func (s recoveryTestService) GetActiveByRoomID(ctx context.Context, roomID string) (*matchDTO.MatchResponse, error) {
	return s.get(ctx, roomID)
}

func recoveryTestManager(t *testing.T, service recoveryTestService) *turnTimerManager {
	t.Helper()
	log, err := logger.New(logger.LevelError, logger.ModeProd)
	if err != nil {
		t.Fatal(err)
	}
	manager := newTurnTimerManager(service, log)
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := manager.Shutdown(ctx); err != nil {
			t.Errorf("timer shutdown: %v", err)
		}
	})
	return manager
}

func expiredRecoveryMatch() *matchDTO.MatchResponse {
	match := testTimerMatch("match-1", model.MatchStatusActive, 3, "place_meeple")
	match.GameState = []byte(`{"version":3,"phase":"place_meeple","turnNumber":4,"turnStartedAt":"2000-01-01T00:00:00Z","currentPlayerId":"actor-1","settings":{"turnTimeSeconds":60}}`)
	return match
}

func awaitRecoverySignal[T any](t *testing.T, signal <-chan T) T {
	t.Helper()
	select {
	case value := <-signal:
		return value
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for timer recovery")
		var zero T
		return zero
	}
}

func TestRecoveryRestoresExpiredTimerImmediatelyWithoutClients(t *testing.T) {
	match := expiredRecoveryMatch()
	requests := make(chan matchDTO.ApplyTurnTimeoutRequest, 1)
	published := make(chan string, 1)
	manager := recoveryTestManager(t, recoveryTestService{
		list: func(context.Context, string, int) ([]matchDTO.MatchResponse, error) {
			return []matchDTO.MatchResponse{*match}, nil
		},
		apply: func(_ context.Context, req matchDTO.ApplyTurnTimeoutRequest) (*matchDTO.MatchResponse, error) {
			requests <- req
			return testTimerMatch("match-1", model.MatchStatusFinished, 4, "finished"), nil
		},
	})
	manager.SetApplyCallback(func(_ context.Context, roomID string, state *matchDTO.MatchResponse) {
		manager.Schedule(state)
		published <- roomID
	})
	go manager.RunRecovery(t.Context(), time.Hour)
	request := awaitRecoverySignal(t, requests)
	if request.ExpectedMatchID != match.ID || request.ExpectedStateVersion != 3 || request.ExpectedPhase != "place_meeple" || request.ExpectedTurnNumber != 4 || request.ExpectedActorID != "actor-1" {
		t.Fatalf("restored timeout request = %#v", request)
	}
	if roomID := awaitRecoverySignal(t, published); roomID != match.RoomID {
		t.Fatalf("published room = %q, want %q", roomID, match.RoomID)
	}
}

func TestRecoveryRetriesDatabaseAndTimeoutFailures(t *testing.T) {
	match := expiredRecoveryMatch()
	var queries, attempts atomic.Int32
	var committed atomic.Bool
	published := make(chan struct{}, 1)
	manager := recoveryTestManager(t, recoveryTestService{
		list: func(context.Context, string, int) ([]matchDTO.MatchResponse, error) {
			if queries.Add(1) == 1 {
				return nil, errors.New("temporary database outage")
			}
			if committed.Load() {
				return nil, nil
			}
			return []matchDTO.MatchResponse{*match}, nil
		},
		apply: func(context.Context, matchDTO.ApplyTurnTimeoutRequest) (*matchDTO.MatchResponse, error) {
			if attempts.Add(1) == 1 {
				return nil, errors.New("temporary persist failure")
			}
			committed.Store(true)
			return testTimerMatch("match-1", model.MatchStatusFinished, 4, "finished"), nil
		},
	})
	manager.SetApplyCallback(func(_ context.Context, _ string, state *matchDTO.MatchResponse) {
		manager.Schedule(state)
		published <- struct{}{}
	})
	go manager.RunRecovery(t.Context(), 5*time.Millisecond)
	awaitRecoverySignal(t, published)
	if attempts.Load() != 2 || queries.Load() < 3 {
		t.Fatalf("queries=%d attempts=%d, want query retry and exactly two timeout attempts", queries.Load(), attempts.Load())
	}
}

func TestRecoveryReadsEveryPageAndPreservesLiveTimers(t *testing.T) {
	var cursors []string
	manager := recoveryTestManager(t, recoveryTestService{
		list: func(_ context.Context, afterID string, limit int) ([]matchDTO.MatchResponse, error) {
			cursors = append(cursors, afterID)
			if limit != turnTimerRecoveryPageSize {
				t.Fatalf("page size = %d", limit)
			}
			start, count := 0, turnTimerRecoveryPageSize
			if afterID != "" {
				start, count = turnTimerRecoveryPageSize, 1
			}
			matches := make([]matchDTO.MatchResponse, count)
			for i := range matches {
				matches[i] = *testTimerMatch(fmt.Sprintf("match-%03d", start+i), model.MatchStatusActive, 1, "place_tile")
				matches[i].RoomID = fmt.Sprintf("room-%03d", start+i)
			}
			return matches, nil
		},
	})
	manager.recoverTimers(t.Context())
	if len(manager.timers) != 101 || len(cursors) != 2 || cursors[0] != "" || cursors[1] != "match-099" {
		t.Fatalf("restored %d timers, cursors=%v", len(manager.timers), cursors)
	}
	first := manager.timers["room-000"]
	manager.recoverTimers(t.Context())
	if manager.timers["room-000"] != first {
		t.Fatal("unchanged recovery snapshot replaced a live timer")
	}
}

func TestRecoveryDoesNotDuplicateRunningTimeout(t *testing.T) {
	match := expiredRecoveryMatch()
	started := make(chan struct{}, 1)
	var attempts atomic.Int32
	manager := recoveryTestManager(t, recoveryTestService{
		list: func(context.Context, string, int) ([]matchDTO.MatchResponse, error) {
			return []matchDTO.MatchResponse{*match}, nil
		},
		apply: func(ctx context.Context, _ matchDTO.ApplyTurnTimeoutRequest) (*matchDTO.MatchResponse, error) {
			attempts.Add(1)
			started <- struct{}{}
			<-ctx.Done()
			return nil, ctx.Err()
		},
	})
	manager.Schedule(match)
	awaitRecoverySignal(t, started)
	manager.mu.Lock()
	entry := manager.timers[match.RoomID]
	manager.mu.Unlock()
	for range 20 {
		manager.recoverTimers(t.Context())
	}
	manager.mu.Lock()
	sameEntry := manager.timers[match.RoomID] == entry
	manager.mu.Unlock()
	if attempts.Load() != 1 || !sameEntry {
		t.Fatal("periodic recovery duplicated a running timeout")
	}
}

func TestTimerShutdownCancelsApplyAndPreventsRescheduling(t *testing.T) {
	started := make(chan struct{}, 1)
	cancelled := make(chan struct{}, 1)
	manager := recoveryTestManager(t, recoveryTestService{
		apply: func(ctx context.Context, _ matchDTO.ApplyTurnTimeoutRequest) (*matchDTO.MatchResponse, error) {
			started <- struct{}{}
			<-ctx.Done()
			cancelled <- struct{}{}
			return testTimerMatch("match-1", model.MatchStatusActive, 4, "place_tile"), nil
		},
	})
	var publications atomic.Int32
	manager.SetApplyCallback(func(context.Context, string, *matchDTO.MatchResponse) { publications.Add(1) })
	manager.Schedule(expiredRecoveryMatch())
	awaitRecoverySignal(t, started)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := manager.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	awaitRecoverySignal(t, cancelled)
	manager.Schedule(expiredRecoveryMatch())
	if len(manager.timers) != 0 || publications.Load() != 0 {
		t.Fatal("timer or publication survived shutdown")
	}
}

func TestTimerShutdownCancelsRecoveryQuery(t *testing.T) {
	started := make(chan struct{}, 1)
	manager := recoveryTestManager(t, recoveryTestService{
		list: func(ctx context.Context, _ string, _ int) ([]matchDTO.MatchResponse, error) {
			started <- struct{}{}
			<-ctx.Done()
			return nil, ctx.Err()
		},
	})
	go manager.RunRecovery(t.Context(), time.Hour)
	awaitRecoverySignal(t, started)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := manager.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestTimeoutPublishesCommittedSnapshotAfterBotFailure(t *testing.T) {
	match := testTimerMatch("match-1", model.MatchStatusActive, 4, "place_tile")
	manager := recoveryTestManager(t, recoveryTestService{
		apply: func(context.Context, matchDTO.ApplyTurnTimeoutRequest) (*matchDTO.MatchResponse, error) {
			return match, errors.New("bot step failed after commit")
		},
	})
	var published *matchDTO.MatchResponse
	manager.SetApplyCallback(func(ctx context.Context, _ string, state *matchDTO.MatchResponse) {
		if ctx.Err() != nil {
			t.Fatal("publication context is cancelled")
		}
		published = state
		manager.Schedule(state)
	})
	manager.applyTimeout(matchDTO.ApplyTurnTimeoutRequest{RoomID: match.RoomID})
	if published != match || manager.timers[match.RoomID] == nil {
		t.Fatal("committed snapshot was not published and scheduled after bot failure")
	}
}
