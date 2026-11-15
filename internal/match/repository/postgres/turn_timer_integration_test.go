package postgres_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	matchPostgres "github.com/webmafia/tumladan/internal/match/repository/postgres"
	"github.com/webmafia/tumladan/internal/model"
)

func TestTurnTimerIntegrationFiltersAndPagesCompactSnapshots(t *testing.T) {
	db := turnTimerIntegrationDB(t)
	// Reading a timer page never needs another query while its rows are open.
	db.SetMaxOpenConns(1)
	roomID := uuid.NewString()
	if _, err := db.ExecContext(t.Context(), `INSERT INTO rooms (id, name, owner_actor_id, status) VALUES ($1, 'Timer recovery', $2, 'playing')`, roomID, uuid.NewString()); err != nil {
		t.Fatal(err)
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	startedAt := now.Add(-time.Minute).Format(time.RFC3339Nano)
	cases := []struct {
		status  model.MatchStatus
		phase   string
		actor   any
		timer   any
		started any
		want    bool
	}{
		{model.MatchStatusActive, "place_tile", "actor-1", 60, startedAt, true},
		{model.MatchStatusFinished, "place_tile", "actor-1", 60, startedAt, false},
		{model.MatchStatusActive, "place_meeple", "actor-2", 120, startedAt, true},
		{model.MatchStatusActive, "place_tile", "actor-1", 0, startedAt, false},
		{model.MatchStatusActive, "place_tile", "actor-3", 30, nil, true},
		{model.MatchStatusActive, "place_tile", "actor-1", -1, startedAt, false},
		{model.MatchStatusActive, "place_tile", "actor-4", 300, startedAt, true},
		{model.MatchStatusActive, "finished", "actor-1", 60, startedAt, false},
		{model.MatchStatusActive, "place_meeple", "actor-5", 60, startedAt, true},
		{model.MatchStatusActive, "place_tile", "", 60, startedAt, false},
		{model.MatchStatusActive, "place_tile", nil, 60, startedAt, false},
		{model.MatchStatusActive, "place_tile", 123, 60, startedAt, false},
		{model.MatchStatusPending, "place_tile", "actor-1", 60, startedAt, false},
		{model.MatchStatusAbandoned, "place_tile", "actor-1", 60, startedAt, false},
		{model.MatchStatusActive, "place_tile", "actor-1", nil, startedAt, false},
		{model.MatchStatusActive, "place_tile", "actor-1", "invalid", startedAt, false},
		{model.MatchStatusActive, "place_tile", "actor-1", "60", startedAt, false},
		{model.MatchStatusActive, "place_tile", "actor-1", map[string]any{"bad": 60}, startedAt, false},
		{model.MatchStatusActive, "place_tile", "actor-1", true, startedAt, false},
	}
	wantIDs := make([]string, 0)
	wantCaseByID := make(map[string]int)
	for i, tc := range cases {
		id := fmt.Sprintf("%08d-0000-0000-0000-000000000000", i+1)
		state, err := json.Marshal(map[string]any{
			"version": 7, "phase": tc.phase, "turnNumber": 3, "currentPlayerId": tc.actor,
			"turnStartedAt": tc.started, "settings": map[string]any{"turnTimeSeconds": tc.timer, "expansions": []string{"large-expansion"}},
			"board": strings.Repeat("tile", 4096), "deck": []string{"private-tile"},
		})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(t.Context(), `INSERT INTO matches (id, room_id, game_type, status, game_state, created_at, updated_at) VALUES ($1, $2, 'carcassonne', $3, $4, $5, $6)`, id, roomID, tc.status, state, now.Add(-time.Hour), now); err != nil {
			t.Fatal(err)
		}
		if tc.want {
			wantIDs = append(wantIDs, id)
			wantCaseByID[id] = i
		}
	}

	repo := matchPostgres.New(db)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	afterID := ""
	gotIDs := make([]string, 0)
	for {
		page, err := repo.ListActiveTurnTimers(ctx, afterID, 2)
		if err != nil {
			t.Fatal(err)
		}
		if page == nil || len(page) > 2 {
			t.Fatalf("invalid timer page: %#v", page)
		}
		if len(page) == 0 {
			break
		}
		for _, match := range page {
			if match.Status != model.MatchStatusActive || match.RoomID != roomID || match.GameType != "carcassonne" || !match.UpdatedAt.Equal(now) || !match.CreatedAt.Equal(now.Add(-time.Hour)) {
				t.Fatalf("timer metadata lost: %#v", match)
			}
			var snapshot map[string]json.RawMessage
			if err := json.Unmarshal(match.GameState, &snapshot); err != nil {
				t.Fatal(err)
			}
			if len(snapshot) != 6 || len(snapshot["board"]) != 0 || len(snapshot["deck"]) != 0 {
				t.Fatalf("timer snapshot contains full game state: %s", match.GameState)
			}
			var settings map[string]json.RawMessage
			if err := json.Unmarshal(snapshot["settings"], &settings); err != nil || len(settings) != 1 {
				t.Fatalf("timer snapshot contains unrelated settings: %s (%v)", snapshot["settings"], err)
			}
			if string(snapshot["version"]) != "7" || string(snapshot["turnNumber"]) != "3" {
				t.Fatalf("timer snapshot lost its concurrency guard: %s", match.GameState)
			}
			var timer struct {
				Phase           string `json:"phase"`
				CurrentPlayerID string `json:"currentPlayerId"`
				TurnStartedAt   string `json:"turnStartedAt"`
				Settings        struct {
					TurnTimeSeconds int `json:"turnTimeSeconds"`
				} `json:"settings"`
			}
			if err := json.Unmarshal(match.GameState, &timer); err != nil {
				t.Fatal(err)
			}
			tc := cases[wantCaseByID[match.ID]]
			if timer.Phase != tc.phase || timer.CurrentPlayerID != tc.actor || timer.Settings.TurnTimeSeconds != tc.timer {
				t.Fatalf("timer snapshot changed its deadline or state guard: %s", match.GameState)
			}
			if tc.started != nil && timer.TurnStartedAt != tc.started {
				t.Fatalf("timer snapshot changed its start time: %s", match.GameState)
			}
			if match.ID == wantIDs[2] && string(snapshot["turnStartedAt"]) != "null" {
				t.Fatalf("legacy timer must retain missing start time for UpdatedAt fallback: %s", match.GameState)
			}
			gotIDs = append(gotIDs, match.ID)
		}
		afterID = page[len(page)-1].ID
		if len(gotIDs) > len(wantIDs) {
			t.Fatal("timer pagination repeated a page")
		}
	}
	if !reflect.DeepEqual(gotIDs, wantIDs) {
		t.Fatalf("timer pages = %v, want %v", gotIDs, wantIDs)
	}
}

func turnTimerIntegrationDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("MATCH_TIMER_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set MATCH_TIMER_TEST_DATABASE_URL to run PostgreSQL timer regressions")
	}
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	schema := "match_timer_" + strings.ReplaceAll(uuid.NewString(), "-", "")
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
			t.Errorf("drop timer integration schema: %v", err)
		}
		_ = admin.Close()
	})
	config, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	config.RuntimeParams["search_path"] = schema
	db = stdlib.OpenDB(*config)
	migrations, err := filepath.Glob(filepath.Join("..", "..", "..", "..", "migrations", "*.up.sql"))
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
