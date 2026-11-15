package postgres_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	analyticsPostgres "github.com/webmafia/tumladan/internal/analytics/repository/postgres"
	"github.com/webmafia/tumladan/internal/event"
	"github.com/webmafia/tumladan/internal/model"
	roomPostgres "github.com/webmafia/tumladan/internal/room/repository/postgres"
)

func TestRoomHistoryIntegrationArchiveKeepsHistoryAndPendingProjection(t *testing.T) {
	db := roomHistoryIntegrationDB(t)
	fixture := seedRoomHistory(t, db)
	repo := roomPostgres.New(db)

	if err := repo.DeleteRoom(t.Context(), fixture.roomID); err != nil {
		t.Fatalf("DeleteRoom() error = %v", err)
	}

	var status string
	var invite sql.NullString
	var participants, matches, players, activities, receipts, pendingEvents int
	err := db.QueryRowContext(t.Context(), `
		SELECT status, invite_code,
		       (SELECT COUNT(*) FROM room_participants WHERE room_id = rooms.id),
		       (SELECT COUNT(*) FROM matches WHERE room_id = rooms.id),
		       (SELECT COUNT(*) FROM match_players WHERE match_id = $2),
		       (SELECT COUNT(*) FROM match_activities WHERE match_id = $2),
		       (SELECT COUNT(*) FROM match_action_receipts WHERE match_id = $2),
		       (SELECT COUNT(*) FROM outbox_events WHERE event_key = $2::TEXT AND published_at IS NULL)
		FROM rooms WHERE id = $1
	`, fixture.roomID, fixture.match.MatchID).Scan(&status, &invite, &participants, &matches, &players, &activities, &receipts, &pendingEvents)
	if err != nil {
		t.Fatal(err)
	}
	if status != "closed" || invite.Valid || participants != 0 || matches != 1 || players != 1 || activities != 1 || receipts != 1 || pendingEvents != 1 {
		t.Fatalf("archive state = status:%s invite:%v participants:%d matches:%d players:%d activities:%d receipts:%d pending:%d",
			status, invite, participants, matches, players, activities, receipts, pendingEvents)
	}

	// Existing closed rows may still carry an invite. Their status must hide
	// them independently of clearing the invite when new rooms are archived.
	execRoomHistorySQL(t, db, `UPDATE rooms SET invite_code = 'OLD-INVITE' WHERE id = $1`, fixture.roomID)
	if _, err := repo.GetByID(t.Context(), fixture.roomID); !errors.Is(err, roomPostgres.ErrNotFound) {
		t.Fatalf("GetByID(closed) error = %v, want ErrNotFound", err)
	}
	if _, err := repo.GetByInviteCode(t.Context(), "OLD-INVITE"); !errors.Is(err, roomPostgres.ErrNotFound) {
		t.Fatalf("GetByInviteCode(closed) error = %v, want ErrNotFound", err)
	}
	if rooms, err := repo.ListPublic(t.Context()); err != nil || len(rooms) != 0 {
		t.Fatalf("ListPublic() = (%v, %v), want no closed rooms", rooms, err)
	}
	if _, _, err := repo.JoinRoom(t.Context(), fixture.roomID, uuid.NewString(), model.ActorTypeUser, "New player", 0); !errors.Is(err, roomPostgres.ErrNotFound) {
		t.Fatalf("JoinRoom(closed) error = %v, want ErrNotFound", err)
	}
	if _, _, err := repo.UpdateSettings(t.Context(), fixture.roomID, func(*model.Room, []model.RoomParticipant) error { return nil }); !errors.Is(err, roomPostgres.ErrNotFound) {
		t.Fatalf("UpdateSettings(closed) error = %v, want ErrNotFound", err)
	}
	if _, _, err := repo.StartRoomWithMatch(t.Context(), fixture.roomID, &model.Match{}, nil); !errors.Is(err, roomPostgres.ErrNotFound) {
		t.Fatalf("StartRoomWithMatch(closed) error = %v, want ErrNotFound", err)
	}
	if err := repo.UpdateStatus(t.Context(), fixture.roomID, model.RoomStatusWaiting); !errors.Is(err, roomPostgres.ErrNotFound) {
		t.Fatalf("UpdateStatus(closed) error = %v, want ErrNotFound", err)
	}
	if err := repo.DeleteRoom(t.Context(), fixture.roomID); !errors.Is(err, roomPostgres.ErrNotFound) {
		t.Fatalf("repeat DeleteRoom() error = %v, want ErrNotFound", err)
	}
	if rooms, err := repo.FindStaleEmptyWaitingRooms(t.Context(), time.Now().Add(time.Hour)); err != nil || len(rooms) != 0 {
		t.Fatalf("FindStaleEmptyWaitingRooms() = (%v, %v), want no closed rooms", rooms, err)
	}

	assertRoomHistoryProjection(t, db, fixture, true)
}

func TestRoomHistoryIntegrationProjectsLegacyEventAfterPhysicalDeletion(t *testing.T) {
	db := roomHistoryIntegrationDB(t)
	fixture := seedRoomHistory(t, db)

	// Reproduce data left behind by the former physical DeleteRoom method.
	execRoomHistorySQL(t, db, `DELETE FROM rooms WHERE id = $1`, fixture.roomID)
	var matches, pendingEvents int
	if err := db.QueryRowContext(t.Context(), `
		SELECT (SELECT COUNT(*) FROM matches),
		       (SELECT COUNT(*) FROM outbox_events WHERE published_at IS NULL)
	`).Scan(&matches, &pendingEvents); err != nil {
		t.Fatal(err)
	}
	if matches != 0 || pendingEvents != 1 {
		t.Fatalf("legacy deletion left matches:%d pending:%d, want 0 and 1", matches, pendingEvents)
	}

	assertRoomHistoryProjection(t, db, fixture, false)
}

func roomHistoryIntegrationDB(t *testing.T) *sql.DB {
	t.Helper()
	dsn := os.Getenv("ROOM_HISTORY_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set ROOM_HISTORY_TEST_DATABASE_URL to run PostgreSQL history regressions")
	}

	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	schema := "room_history_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := admin.ExecContext(t.Context(), "CREATE SCHEMA "+schema); err != nil {
		_ = admin.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() {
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
	config.RuntimeParams["application_name"] = schema
	db := stdlib.OpenDB(*config)
	t.Cleanup(func() { _ = db.Close() })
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

type roomHistoryFixture struct {
	roomID  string
	eventID string
	match   event.MatchFinished
}

func seedRoomHistory(t *testing.T, db *sql.DB) roomHistoryFixture {
	t.Helper()
	roomID, matchID, userID, eventID := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	now := time.Now().UTC().Truncate(time.Microsecond)
	fixture := roomHistoryFixture{
		roomID:  roomID,
		eventID: eventID,
		match: event.MatchFinished{
			MatchID: matchID, RoomID: roomID, GameType: "carcassonne",
			TerminationReason: model.MatchTerminationReasonNormalCompletion,
			TerminatedAt:      now,
			Players: []event.MatchFinishedPlayer{{
				ActorID: userID, ActorType: model.ActorTypeUser, DisplayName: "History player", Score: 42, IsWinner: true,
			}},
		},
	}
	execRoomHistorySQL(t, db, `INSERT INTO users (id, nickname, email, password_hash) VALUES ($1, 'history-player', 'history@example.test', 'unused')`, userID)
	execRoomHistorySQL(t, db, `INSERT INTO rooms (id, name, is_private, invite_code, owner_actor_id, owner_actor_type, status) VALUES ($1, 'History room', FALSE, 'HISTORY', $2, 'user', 'waiting')`, roomID, userID)
	execRoomHistorySQL(t, db, `INSERT INTO room_participants (room_id, actor_id, actor_type, display_name) VALUES ($1, $2, 'user', 'History player')`, roomID, userID)
	execRoomHistorySQL(t, db, `INSERT INTO matches (id, room_id, game_type, status, game_state, termination_reason, terminated_at) VALUES ($1, $2, 'carcassonne', 'finished', '{"version":2,"phase":"finished"}', 'normal_completion', $3)`, matchID, roomID, now)
	execRoomHistorySQL(t, db, `INSERT INTO match_players (match_id, actor_id, actor_type, display_name, seat) VALUES ($1, $2, 'user', 'History player', 0)`, matchID, userID)
	execRoomHistorySQL(t, db, `INSERT INTO match_activities (id, match_id, state_version, ordinal, turn_number, actor_id, type) VALUES ($1, $2, 2, 0, 1, $3, 'tile_placed')`, uuid.NewString(), matchID, userID)
	execRoomHistorySQL(t, db, `INSERT INTO match_action_receipts (room_id, match_id, actor_id, action_id, request_hash, status, state_version) VALUES ($1, $2, $3, 'last-action', $4, 'accepted', 2)`, roomID, matchID, userID, strings.Repeat("a", 64))
	data, err := json.Marshal(fixture.match)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(event.Envelope{ID: eventID, Type: event.MatchFinishedType, Version: 1, OccurredAt: now, Data: data})
	if err != nil {
		t.Fatal(err)
	}
	execRoomHistorySQL(t, db, `INSERT INTO outbox_events (id, topic, event_key, event_type, payload) VALUES ($1, $2, $3, $4, $5)`, eventID, event.MatchEventsTopic, matchID, event.MatchFinishedType, payload)
	return fixture
}

func assertRoomHistoryProjection(t *testing.T, db *sql.DB, fixture roomHistoryFixture, hasMatch bool) {
	t.Helper()
	repo := analyticsPostgres.New(db)
	applied, err := repo.ApplyMatchFinished(t.Context(), "history-regression", fixture.eventID, fixture.match)
	if err != nil || !applied {
		t.Fatalf("ApplyMatchFinished() = (%v, %v), want (true, nil)", applied, err)
	}
	applied, err = repo.ApplyMatchFinished(t.Context(), "history-regression", fixture.eventID, fixture.match)
	if err != nil || applied {
		t.Fatalf("duplicate ApplyMatchFinished() = (%v, %v), want (false, nil)", applied, err)
	}
	var matches, wins, totalScore, achievements, linkedAchievements int
	if err := db.QueryRowContext(t.Context(), `
		SELECT matches, wins, total_score,
		       (SELECT COUNT(*) FROM user_achievements WHERE user_id = $1),
		       (SELECT COUNT(*) FROM user_achievements WHERE user_id = $1 AND match_id IS NOT NULL)
		FROM user_game_stats WHERE user_id = $1 AND game_type = 'carcassonne'
	`, fixture.match.Players[0].ActorID).Scan(&matches, &wins, &totalScore, &achievements, &linkedAchievements); err != nil {
		t.Fatal(err)
	}
	expectedLinks := 0
	if hasMatch {
		expectedLinks = 3
	}
	if matches != 1 || wins != 1 || totalScore != 42 || achievements != 3 || linkedAchievements != expectedLinks {
		t.Fatalf("projection = matches:%d wins:%d score:%d achievements:%d linked:%d, want 1,1,42,3,%d",
			matches, wins, totalScore, achievements, linkedAchievements, expectedLinks)
	}
}

func execRoomHistorySQL(t *testing.T, db *sql.DB, query string, args ...any) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), query, args...); err != nil {
		t.Fatal(err)
	}
}
