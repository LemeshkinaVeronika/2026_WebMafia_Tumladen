package postgres

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

func TestHistoryIntegrationSingleConnectionAndConcurrentProfiles(t *testing.T) {
	db := historyIntegrationDB(t)
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	userID, outsiderID, emptyUserID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	roomID, activeRoomID := uuid.NewString(), uuid.NewString()
	newerID, olderID, outsiderMatchID, activeID := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	botID := uuid.NewString()
	now := time.Now().UTC().Truncate(time.Microsecond)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
			t.Fatal(err)
		}
	}
	for i, id := range []string{userID, outsiderID, emptyUserID} {
		exec(`INSERT INTO users (id, nickname, email, password_hash, avatar_url) VALUES ($1, $2, $3, 'unused', 'avatar.png')`,
			id, fmt.Sprintf("history-%d", i), fmt.Sprintf("history-%d@example.test", i))
	}
	exec(`INSERT INTO rooms (id, name, owner_actor_id, owner_actor_type, status) VALUES ($1, 'Archived history', $2, 'user', 'closed')`, roomID, userID)
	exec(`INSERT INTO rooms (id, name, owner_actor_id, owner_actor_type, status) VALUES ($1, 'Active game', $2, 'user', 'playing')`, activeRoomID, userID)
	for i, id := range []string{newerID, olderID, outsiderMatchID} {
		terminatedAt := now.Add(-time.Duration(i) * time.Hour)
		exec(`INSERT INTO matches (id, room_id, game_type, status, game_state, result, termination_reason, terminated_at)
			VALUES ($1, $2, 'carcassonne', 'finished', '{"version":2}', '{"winners":[],"finalScores":[]}', 'normal_completion', $3)`,
			id, roomID, terminatedAt)
	}
	exec(`INSERT INTO matches (id, room_id, game_type, status, game_state) VALUES ($1, $2, 'carcassonne', 'active', '{"version":1}')`, activeID, activeRoomID)
	for _, id := range []string{newerID, olderID, activeID} {
		exec(`INSERT INTO match_players (match_id, actor_id, actor_type, display_name, seat) VALUES ($1, $2, 'user', 'Profile player', 0)`, id, userID)
	}
	exec(`INSERT INTO match_players (match_id, actor_id, actor_type, display_name, seat) VALUES ($1, $2, 'user', 'Other player', 0)`, outsiderMatchID, outsiderID)
	exec(`INSERT INTO match_players (match_id, actor_id, actor_type, display_name, bot_difficulty, seat, disconnected_at)
		VALUES ($1, $2, 'bot', 'History bot', 'hard', 1, $3)`, newerID, botID, now)

	repo := New(db)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	check := func() error {
		matches, err := repo.ListFinishedMatchesByUserID(ctx, userID)
		if err != nil {
			return err
		}
		if len(matches) != 2 || matches[0].Match.ID != newerID || matches[1].Match.ID != olderID {
			return fmt.Errorf("history must contain only this user's finished matches in date order: %+v", matches)
		}
		if len(matches[0].Players) != 2 || len(matches[1].Players) != 1 || matches[0].Players[0].ActorID != userID || matches[0].Players[1].ActorID != botID {
			return fmt.Errorf("players must be grouped by match and ordered by seat: %+v", matches)
		}
		if matches[0].Players[0].AvatarURL != "avatar.png" || matches[0].Players[1].BotDifficulty != "hard" || matches[0].Players[1].DisconnectedAt == nil {
			return fmt.Errorf("batch query lost player attributes: %+v", matches[0].Players)
		}
		return nil
	}
	if err := check(); err != nil {
		t.Fatal(err)
	}
	results := make(chan error, 8)
	for range 8 {
		go func() { results <- check() }()
	}
	for range 8 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if matches, err := repo.ListFinishedMatchesByUserID(ctx, emptyUserID); err != nil || matches == nil || len(matches) != 0 {
		t.Fatalf("empty profile history = (%v, %v)", matches, err)
	}
}

func historyIntegrationDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("USER_HISTORY_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set USER_HISTORY_TEST_DATABASE_URL to run PostgreSQL profile regressions")
	}
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	schema := "profile_history_" + strings.ReplaceAll(uuid.NewString(), "-", "")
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
			t.Errorf("drop integration schema: %v", err)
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
		t.Fatalf("find migrations: %v, %v", migrations, err)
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
