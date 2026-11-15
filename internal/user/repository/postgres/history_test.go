package postgres

import (
	"context"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

// pgx accepts UUID-array arguments; sqlmock needs a driver.Value for matching.
type historyArrayConverter struct{}

func (historyArrayConverter) ConvertValue(value any) (driver.Value, error) {
	if ids, ok := value.([]string); ok {
		encoded, err := json.Marshal(ids)
		return string(encoded), err
	}
	return driver.DefaultParameterConverter.ConvertValue(value)
}

func historyRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{
		"id", "room_id", "game_type", "status", "game_state", "result", "termination_reason",
		"terminated_by_actor_id", "terminated_at", "created_at", "updated_at",
	})
}

func historyPlayerRows() *sqlmock.Rows {
	return sqlmock.NewRows([]string{
		"match_id", "actor_id", "actor_type", "display_name", "bot_difficulty", "avatar_url", "seat", "disconnected_at",
	})
}

func TestFinishedHistoryLoadsPlayersInOneBatchWithSingleConnection(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.ValueConverterOption(historyArrayConverter{}))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	now := time.Now().UTC()
	rows := historyRows().
		AddRow("newer", "room-a", "carcassonne", "finished", []byte(`{}`), nil, "normal_completion", nil, now, now, now).
		AddRow("older", "room-b", "carcassonne", "finished", []byte(`{}`), nil, "player_left", nil, now, now, now).
		AddRow("empty", "room-c", "carcassonne", "finished", []byte(`{}`), nil, "room_deleted", nil, now, now, now)
	mock.ExpectQuery("FROM matches m").WithArgs("user-id").WillReturnRows(rows).RowsWillBeClosed()
	mock.ExpectQuery(`WHERE mp.match_id = ANY\(\$1::UUID\[\]\)`).
		WithArgs(`["newer","older","empty"]`).
		WillReturnRows(historyPlayerRows().
			AddRow("older", "guest", "guest", "Guest", "", "", 0, nil).
			AddRow("newer", "user-id", "user", "User", "", "avatar.png", 0, nil).
			AddRow("newer", "bot", "bot", "Bot", "hard", "", 1, now)).RowsWillBeClosed()

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	matches, err := New(db).ListFinishedMatchesByUserID(ctx, "user-id")
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 3 || matches[0].Match.ID != "newer" || matches[1].Match.ID != "older" || matches[2].Match.ID != "empty" {
		t.Fatalf("match ordering changed: %+v", matches)
	}
	if len(matches[0].Players) != 2 || matches[0].Players[0].ActorID != "user-id" || matches[0].Players[1].ActorID != "bot" {
		t.Fatalf("newer players were assigned incorrectly: %+v", matches[0].Players)
	}
	if matches[0].Players[0].AvatarURL != "avatar.png" || matches[0].Players[1].BotDifficulty != "hard" || matches[0].Players[1].DisconnectedAt == nil {
		t.Fatalf("player details were lost: %+v", matches[0].Players)
	}
	if len(matches[1].Players) != 1 || matches[1].Players[0].ActorID != "guest" || matches[2].Players == nil || len(matches[2].Players) != 0 {
		t.Fatalf("older/empty match players were assigned incorrectly: %+v", matches)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestFinishedHistoryWithoutMatchesSkipsPlayerQuery(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mock.ExpectQuery("FROM matches m").WithArgs("user-id").WillReturnRows(historyRows()).RowsWillBeClosed()
	matches, err := New(db).ListFinishedMatchesByUserID(t.Context(), "user-id")
	if err != nil || matches == nil || len(matches) != 0 {
		t.Fatalf("empty history = (%v, %v), want non-nil empty slice", matches, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestFinishedHistoryReturnsReadAndBatchErrors(t *testing.T) {
	for _, failBatch := range []bool{false, true} {
		name := "match rows"
		if failBatch {
			name = "player batch"
		}
		t.Run(name, func(t *testing.T) {
			db, mock, err := sqlmock.New(sqlmock.ValueConverterOption(historyArrayConverter{}))
			if err != nil {
				t.Fatal(err)
			}
			defer db.Close()
			now := time.Now().UTC()
			expected := errors.New("temporary read failure")
			rows := historyRows().AddRow("match", "room", "carcassonne", "finished", []byte(`{}`), nil, nil, nil, nil, now, now)
			if !failBatch {
				rows.RowError(0, expected)
			}
			mock.ExpectQuery("FROM matches m").WithArgs("user-id").WillReturnRows(rows).RowsWillBeClosed()
			if failBatch {
				mock.ExpectQuery("WHERE mp.match_id = ANY").WithArgs(`["match"]`).WillReturnError(expected)
			}
			matches, err := New(db).ListFinishedMatchesByUserID(t.Context(), "user-id")
			if !errors.Is(err, expected) || matches != nil || !strings.Contains(err.Error(), "ListFinishedMatchesByUserID") {
				t.Fatalf("failed history = (%v, %v), want wrapped read failure and no partial results", matches, err)
			}
			if err := mock.ExpectationsWereMet(); err != nil {
				t.Fatal(err)
			}
		})
	}
}
