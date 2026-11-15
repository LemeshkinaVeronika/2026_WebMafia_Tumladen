package ws

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	carcassonneDTO "github.com/webmafia/tumladan/internal/game/carcassonne/dto"
	carcassonneService "github.com/webmafia/tumladan/internal/game/carcassonne/service"
	gameService "github.com/webmafia/tumladan/internal/game/service"
	matchDTO "github.com/webmafia/tumladan/internal/match/dto"
	matchPostgres "github.com/webmafia/tumladan/internal/match/repository/postgres"
	matchService "github.com/webmafia/tumladan/internal/match/service"
	"github.com/webmafia/tumladan/internal/model"
	"github.com/webmafia/tumladan/pkg/logger"
)

func TestTurnTimerIntegrationReplicasRecoverExpiredGameWithoutClients(t *testing.T) {
	redisURL := os.Getenv("REDIS_TEST_URL")
	if redisURL == "" {
		t.Skip("set REDIS_TEST_URL to run timer recovery across replicas")
	}
	db := recoveredTurnIntegrationDB(t)
	engine, err := carcassonneService.NewEngine()
	if err != nil {
		t.Fatal(err)
	}
	registry, err := gameService.NewRegistry(engine)
	if err != nil {
		t.Fatal(err)
	}
	games := gameService.NewFacade(registry)
	room := &model.Room{
		ID: uuid.NewString(), GameType: engine.GameType(),
		Settings: model.JSONB(`{"turnTimeSeconds":30}`),
	}
	participants := []model.RoomParticipant{
		{ActorID: uuid.NewString(), ActorType: model.ActorTypeGuest, DisplayName: "First player"},
		{ActorID: uuid.NewString(), ActorType: model.ActorTypeGuest, DisplayName: "Second player"},
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO rooms (id, name, owner_actor_id, status) VALUES ($1, 'Recovered timer', $2, 'playing')`, room.ID, participants[0].ActorID); err != nil {
		t.Fatal(err)
	}
	match, players, err := games.BuildInitialMatch(room, participants)
	if err != nil {
		t.Fatal(err)
	}
	var initial carcassonneDTO.GameState
	if err := json.Unmarshal(match.GameState, &initial); err != nil {
		t.Fatal(err)
	}
	if initial.Version != 1 || initial.TurnNumber != 1 || len(initial.Board) != 1 || match.Status != model.MatchStatusActive {
		t.Fatalf("invalid initial game fixture: %#v", initial)
	}
	// UpdatedAt deliberately stays recent: recovery must use the persisted turn
	// start rather than grant a fresh turn after a process restart.
	initial.TurnStartedAt = time.Now().Add(-time.Minute).UTC().Format(time.RFC3339)
	match.GameState, err = json.Marshal(initial)
	if err != nil {
		t.Fatal(err)
	}
	repo := matchPostgres.New(db)
	if err := repo.Create(t.Context(), match, players); err != nil {
		t.Fatal(err)
	}

	log, err := logger.New(logger.LevelError, logger.ModeProd)
	if err != nil {
		t.Fatal(err)
	}
	prefix := "test:recovered-turn:" + uuid.NewString()
	newLocker := func() *matchService.RedisRoomLocker {
		t.Helper()
		locker, err := matchService.NewRedisRoomLocker(redisURL, prefix)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(locker.Close)
		return locker
	}
	gate := newLocker()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, unlock, err := gate.Lock(ctx, room.ID)
	if err != nil {
		t.Fatal(err)
	}
	release := sync.OnceFunc(unlock)
	defer release()

	managers := make([]*turnTimerManager, 2)
	for i := range managers {
		service := matchService.NewWithRoomLocker(matchPostgres.New(db), nil, games, newLocker())
		managers[i] = newTurnTimerManager(service, log)
	}
	t.Cleanup(func() {
		shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer shutdownCancel()
		for _, manager := range managers {
			if err := manager.Shutdown(shutdownCtx); err != nil {
				t.Errorf("shutdown recovered timer: %v", err)
			}
		}
	})
	var publications atomic.Int32
	published := make(chan *matchDTO.MatchResponse, 2)
	for _, manager := range managers {
		manager.SetApplyCallback(func(_ context.Context, _ string, state *matchDTO.MatchResponse) {
			publications.Add(1)
			manager.Schedule(state)
			published <- state
		})
		// Both empty process-local managers discover the same expired turn while
		// its Redis lock is held. No WebSocket client or join event is involved.
		manager.recoverTimers(ctx)
		manager.mu.Lock()
		entry := manager.timers[room.ID]
		restored := entry != nil && entry.version == 1 && !entry.deadline.After(time.Now())
		manager.mu.Unlock()
		if !restored {
			t.Fatal("replica did not restore the expired persisted turn")
		}
	}
	release()

	select {
	case state := <-published:
		if state.ID != match.ID || state.RoomID != room.ID {
			t.Fatal("recovered timeout published a different game")
		}
	case <-ctx.Done():
		t.Fatal("recovered turn was not applied and published")
	}

	// The winning replica schedules the next turn from its result; the losing
	// replica refreshes after a state conflict. Wait for both to observe v2.
	ticker := time.NewTicker(5 * time.Millisecond)
	defer ticker.Stop()
	for {
		current := 0
		for _, manager := range managers {
			manager.mu.Lock()
			entry := manager.timers[room.ID]
			if entry != nil && entry.version == 2 && entry.deadline.After(time.Now()) {
				current++
			}
			manager.mu.Unlock()
		}
		if current == len(managers) {
			break
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatal("replicas did not converge on the next turn")
		}
	}

	persisted, _, err := repo.GetByID(ctx, match.ID)
	if err != nil {
		t.Fatal(err)
	}
	var state carcassonneDTO.GameState
	if err := json.Unmarshal(persisted.GameState, &state); err != nil {
		t.Fatal(err)
	}
	if state.Version != 2 || state.TurnNumber != 2 || len(state.Board) != 2 || state.CurrentPlayerID != participants[1].ActorID || state.Phase != carcassonneDTO.PhasePlaceTile {
		t.Fatalf("recovered timeout must advance exactly once: version=%d turn=%d tiles=%d actor=%q phase=%q", state.Version, state.TurnNumber, len(state.Board), state.CurrentPlayerID, state.Phase)
	}
	if state.Board[1].PlacedBy != participants[0].ActorID || publications.Load() != 1 {
		t.Fatalf("recovered timeout must publish one automatic placement: placedBy=%q publications=%d", state.Board[1].PlacedBy, publications.Load())
	}
	activities, err := repo.ListRecentActivities(ctx, match.ID, state.Version, 10)
	if err != nil || len(activities) != 1 || activities[0].Type != "tile_placed" {
		t.Fatalf("recovered timeout activities = (%#v, %v), want one tile placement", activities, err)
	}
}

func recoveredTurnIntegrationDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("MATCH_TIMER_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set MATCH_TIMER_TEST_DATABASE_URL to run persisted turn recovery")
	}
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	schema := "recovered_turn_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := admin.ExecContext(t.Context(), "CREATE SCHEMA "+schema); err != nil {
		_ = admin.Close()
		t.Fatal(err)
	}
	var db *sql.DB
	t.Cleanup(func() {
		if db != nil {
			_ = db.Close()
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := admin.ExecContext(ctx, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Errorf("drop recovered turn schema: %v", err)
		}
		_ = admin.Close()
	})
	config, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	config.RuntimeParams["search_path"] = schema
	db = stdlib.OpenDB(*config)
	migrations, err := filepath.Glob(filepath.Join("..", "..", "migrations", "*.up.sql"))
	if err != nil || len(migrations) == 0 {
		t.Fatalf("find migrations: files=%v error=%v", migrations, err)
	}
	for _, migration := range migrations {
		contents, err := os.ReadFile(migration)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(t.Context(), string(contents)); err != nil {
			t.Fatalf("apply %s: %v", migration, err)
		}
	}
	return db
}
