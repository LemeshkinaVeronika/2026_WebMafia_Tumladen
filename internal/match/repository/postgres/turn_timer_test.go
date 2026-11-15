package postgres

import (
	"errors"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
)

func TestListActiveTurnTimersReturnsIterationError(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	readErr := errors.New("connection lost while reading timers")
	now := time.Now().UTC()
	rows := sqlmock.NewRows([]string{"id", "room_id", "game_type", "created_at", "updated_at", "game_state"}).
		AddRow("match-1", "room-1", "carcassonne", now, now, []byte(`{"version":1}`)).
		AddRow("match-2", "room-2", "carcassonne", now, now, []byte(`{"version":1}`)).
		RowError(1, readErr)
	mock.ExpectQuery("SELECT id, room_id, game_type").WithArgs("", 100).WillReturnRows(rows).RowsWillBeClosed()
	if matches, err := New(db).ListActiveTurnTimers(t.Context(), "", 100); !errors.Is(err, readErr) || matches != nil {
		t.Fatalf("ListActiveTurnTimers() = (%v, %v), want read error without partial page", matches, err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}
