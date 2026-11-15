package service

import (
	"context"
	"errors"
	"sync"
	"testing"

	gameService "github.com/webmafia/tumladan/internal/game/service"
	matchDTO "github.com/webmafia/tumladan/internal/match/dto"
	"github.com/webmafia/tumladan/internal/model"
)

func TestApplyTurnTimeoutConcurrentRequestsAdvanceOnce(t *testing.T) {
	repo, engine, service := newTurnTimeoutTestService(t)
	const requests = 12
	start := make(chan struct{})
	results := make(chan error, requests)
	var workers sync.WaitGroup
	ctx := t.Context()
	for range requests {
		workers.Add(1)
		go func() {
			defer workers.Done()
			<-start
			_, err := service.ApplyTurnTimeout(ctx, testTurnTimeoutRequest())
			results <- err
		}()
	}
	close(start)
	workers.Wait()
	close(results)

	accepted := 0
	for err := range results {
		if err == nil {
			accepted++
		} else if !errors.Is(err, ErrMatchStateConflict) {
			t.Fatalf("ApplyTurnTimeout() error = %v, want stale-state rejection", err)
		}
	}
	if accepted != 1 || engine.timeoutCalls != 1 || repo.updateCalls != 1 || gameStateVersion(repo.match.GameState) != 2 {
		t.Fatalf("accepted=%d engine calls=%d persisted=%d version=%d; want 1, 1, 1, 2", accepted, engine.timeoutCalls, repo.updateCalls, gameStateVersion(repo.match.GameState))
	}
}

func TestApplyTurnTimeoutRejectsStaleSnapshotBeforeApplying(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*matchDTO.ApplyTurnTimeoutRequest)
	}{
		{"match", func(req *matchDTO.ApplyTurnTimeoutRequest) { req.ExpectedMatchID = "old-match" }},
		{"version", func(req *matchDTO.ApplyTurnTimeoutRequest) { req.ExpectedStateVersion = 0 }},
		{"turn", func(req *matchDTO.ApplyTurnTimeoutRequest) { req.ExpectedTurnNumber = 0 }},
		{"actor", func(req *matchDTO.ApplyTurnTimeoutRequest) { req.ExpectedActorID = "actor-2" }},
		{"phase", func(req *matchDTO.ApplyTurnTimeoutRequest) { req.ExpectedPhase = "place_meeple" }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo, engine, service := newTurnTimeoutTestService(t)
			req := testTurnTimeoutRequest()
			tc.mutate(&req)
			if response, err := service.ApplyTurnTimeout(t.Context(), req); response != nil || !errors.Is(err, ErrMatchStateConflict) {
				t.Fatalf("ApplyTurnTimeout() = (%#v, %v), want stale-state rejection", response, err)
			}
			if engine.timeoutCalls != 0 || repo.persistCalls != 0 {
				t.Fatalf("engine calls=%d persist calls=%d; stale timeout must not advance the match", engine.timeoutCalls, repo.persistCalls)
			}
		})
	}
}

func TestApplyTurnTimeoutRetriesAfterTransientPersistenceFailure(t *testing.T) {
	repo, engine, service := newTurnTimeoutTestService(t)
	temporaryErr := errors.New("temporary database outage")
	repo.persistErr = temporaryErr
	req := testTurnTimeoutRequest()

	if response, err := service.ApplyTurnTimeout(t.Context(), req); response != nil || !errors.Is(err, temporaryErr) {
		t.Fatalf("first ApplyTurnTimeout() = (%#v, %v), want transient error", response, err)
	}
	if version := gameStateVersion(repo.match.GameState); version != 1 {
		t.Fatalf("failed write changed version to %d, want 1", version)
	}
	response, err := service.ApplyTurnTimeout(t.Context(), req)
	if err != nil || response == nil || gameStateVersion(response.GameState) != 2 {
		t.Fatalf("retry ApplyTurnTimeout() = (%#v, %v), want committed version 2", response, err)
	}
	if engine.timeoutCalls != 2 || repo.persistCalls != 2 || repo.updateCalls != 1 {
		t.Fatalf("engine calls=%d persist attempts=%d successful writes=%d; want 2, 2, 1", engine.timeoutCalls, repo.persistCalls, repo.updateCalls)
	}
}

func TestApplyTurnTimeoutReturnsCommittedStateWhenBotStepFails(t *testing.T) {
	for _, historyFails := range []bool{false, true} {
		name := "with activities"
		if historyFails {
			name = "when activity query also fails"
		}
		t.Run(name, func(t *testing.T) {
			repo, engine, service := newTurnTimeoutTestService(t)
			botErr := errors.New("bot action unavailable")
			engine.botBuildErr = botErr
			engine.result.NextState = model.JSONB(`{"version":1,"phase":"place_tile","turnNumber":2,"currentPlayerId":"bot-1"}`)
			engine.result.Events = []gameService.GameEvent{{ID: "timeout-event", Type: "tile_placed"}}
			repo.players = []model.MatchPlayer{{MatchID: repo.match.ID, ActorID: "bot-1", ActorType: model.ActorTypeBot}}
			if historyFails {
				repo.activitiesErr = errors.New("activity query unavailable")
			}

			response, err := service.ApplyTurnTimeout(t.Context(), testTurnTimeoutRequest())
			if !errors.Is(err, botErr) || response == nil || gameStateVersion(response.GameState) != 2 {
				t.Fatalf("ApplyTurnTimeout() = (%#v, %v), want committed version 2 and bot error", response, err)
			}
			if len(response.Events) != 1 || response.Events[0].ID != "timeout-event" {
				t.Fatalf("returned events=%#v, want committed timeout event", response.Events)
			}
			if engine.timeoutCalls != 1 || repo.updateCalls != 1 {
				t.Fatalf("timeout engine calls=%d successful writes=%d; want 1, 1", engine.timeoutCalls, repo.updateCalls)
			}
		})
	}
}

func TestListActiveTurnTimersUsesCompactSnapshots(t *testing.T) {
	repo, _, service := newTurnTimeoutTestService(t)
	repo.timerMatches = []model.Match{*repo.match}

	responses, err := service.ListActiveTurnTimers(t.Context(), "previous-match", 100)
	if err != nil || len(responses) != 1 {
		t.Fatalf("ListActiveTurnTimers() = (%#v, %v), want one persisted snapshot", responses, err)
	}
	if repo.timerAfterID != "previous-match" || repo.timerLimit != 100 || repo.getActiveCalls != 0 || repo.activitiesQueries != 0 {
		t.Fatalf("cursor=%s limit=%d active queries=%d activity queries=%d", repo.timerAfterID, repo.timerLimit, repo.getActiveCalls, repo.activitiesQueries)
	}
	if responses[0].ID != repo.match.ID || responses[0].UpdatedAt == "" || string(responses[0].GameState) != string(repo.match.GameState) {
		t.Fatalf("timer response=%#v, want persisted ID, timestamp and state", responses[0])
	}
	repo.timerErr = errors.New("database unavailable")
	if _, err := service.ListActiveTurnTimers(t.Context(), "", 100); !errors.Is(err, repo.timerErr) {
		t.Fatalf("ListActiveTurnTimers() error=%v, want database error", err)
	}
}

func testTurnTimeoutRequest() matchDTO.ApplyTurnTimeoutRequest {
	return matchDTO.ApplyTurnTimeoutRequest{
		RoomID: "room-1", ExpectedMatchID: "match-1", ExpectedActorID: "actor-1",
		ExpectedPhase: "place_tile", ExpectedTurnNumber: 1, ExpectedStateVersion: 1,
	}
}

func newTurnTimeoutTestService(t *testing.T) (*turnTimeoutRepo, *turnTimeoutEngine, *Service) {
	t.Helper()
	repo := &turnTimeoutRepo{reliableActionRepo: &reliableActionRepo{
		match: testReliableMatch(model.MatchStatusActive, `{"version":1,"phase":"place_tile","turnNumber":1,"currentPlayerId":"actor-1"}`),
	}}
	engine := &turnTimeoutEngine{reliableActionEngine: reliableActionEngine{result: gameService.ApplyActionResult{
		NextState: model.JSONB(`{"version":1,"phase":"place_tile","turnNumber":2,"currentPlayerId":"actor-2"}`), NextStatus: model.MatchStatusActive,
	}}}
	registry, err := gameService.NewRegistry(engine)
	if err != nil {
		t.Fatal(err)
	}
	return repo, engine, New(repo, nil, gameService.NewFacade(registry))
}

type turnTimeoutRepo struct {
	*reliableActionRepo
	persistCalls      int
	persistErr        error
	activitiesQueries int
	activitiesErr     error
	timerMatches      []model.Match
	timerErr          error
	timerAfterID      string
	timerLimit        int
}

func (r *turnTimeoutRepo) PersistActionResult(ctx context.Context, matchID string, version int, state model.JSONB, status model.MatchStatus, result *model.JSONB, receipt *model.MatchActionReceipt, activities []model.MatchActivity) error {
	r.persistCalls++
	if err := r.persistErr; err != nil {
		r.persistErr = nil
		return err
	}
	return r.reliableActionRepo.PersistActionResult(ctx, matchID, version, state, status, result, receipt, activities)
}

func (r *turnTimeoutRepo) ListRecentActivities(ctx context.Context, matchID string, version, limit int) ([]model.MatchActivity, error) {
	r.activitiesQueries++
	if r.activitiesErr != nil {
		return nil, r.activitiesErr
	}
	return r.reliableActionRepo.ListRecentActivities(ctx, matchID, version, limit)
}

func (r *turnTimeoutRepo) ListActiveTurnTimers(_ context.Context, afterID string, limit int) ([]model.Match, error) {
	r.timerAfterID, r.timerLimit = afterID, limit
	return r.timerMatches, r.timerErr
}

type turnTimeoutEngine struct {
	reliableActionEngine
	timeoutCalls int
}

func (e *turnTimeoutEngine) ApplyTurnTimeout(context.Context, *model.Match, []model.MatchPlayer) (gameService.ApplyActionResult, error) {
	e.timeoutCalls++
	return e.result, e.err
}
