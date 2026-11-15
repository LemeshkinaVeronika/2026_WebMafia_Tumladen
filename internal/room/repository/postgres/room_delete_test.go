package postgres

import (
	"errors"
	"regexp"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/webmafia/tumladan/internal/model"
)

func TestDeleteRoomArchivesRoomAndClearsParticipantsAtomically(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	mock.ExpectBegin()
	expectDeletableRoom(mock, model.RoomStatusWaiting)
	mock.ExpectExec("UPDATE rooms SET status = 'closed', invite_code = NULL, last_empty_at = NULL, updated_at = NOW\\(\\) WHERE id = \\$1").
		WithArgs("room-1").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("DELETE FROM room_participants WHERE room_id = \\$1").
		WithArgs("room-1").WillReturnResult(sqlmock.NewResult(0, 2))
	mock.ExpectCommit()

	if err := New(db).DeleteRoom(t.Context(), "room-1"); err != nil {
		t.Fatalf("DeleteRoom() error = %v", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestDeleteRoomRollsBackArchiveIfParticipantRemovalFails(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	removeErr := errors.New("participant removal failed")
	mock.ExpectBegin()
	expectDeletableRoom(mock, model.RoomStatusWaiting)
	mock.ExpectExec("UPDATE rooms").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("DELETE FROM room_participants").WillReturnError(removeErr)
	mock.ExpectRollback()

	if err := New(db).DeleteRoom(t.Context(), "room-1"); !errors.Is(err, removeErr) {
		t.Fatalf("DeleteRoom() error = %v, want removal error", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestDeleteRoomRefusesActiveRoom(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	mock.ExpectBegin()
	expectDeletableRoom(mock, model.RoomStatusPlaying)
	mock.ExpectRollback()

	if err := New(db).DeleteRoom(t.Context(), "room-1"); !errors.Is(err, ErrForbiddenDeleteActiveRoom) {
		t.Fatalf("DeleteRoom() error = %v, want active room error", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func TestDeletedRoomIsNotFoundOnRepeatDelete(t *testing.T) {
	db, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	mock.ExpectBegin()
	mock.ExpectQuery("FROM rooms WHERE id = \\$1 AND status != 'closed' FOR UPDATE").
		WithArgs("room-1").WillReturnRows(sqlmock.NewRows([]string{"id"}))
	mock.ExpectRollback()

	if err := New(db).DeleteRoom(t.Context(), "room-1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("DeleteRoom() error = %v, want ErrNotFound", err)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
}

func expectDeletableRoom(mock sqlmock.Sqlmock, status model.RoomStatus) {
	now := time.Date(2026, 11, 13, 10, 0, 0, 0, time.UTC)
	mock.ExpectQuery(regexp.QuoteMeta("FROM rooms WHERE id = $1 AND status != 'closed' FOR UPDATE")).
		WithArgs("room-1").WillReturnRows(sqlmock.NewRows([]string{
		"id", "name", "is_private", "invite_code", "owner_actor_id", "owner_actor_type", "status",
		"game_type", "max_players", "settings", "last_empty_at", "created_at", "updated_at",
	}).AddRow("room-1", "Room", false, "INVITE", "user-1", model.ActorTypeUser, status,
		"carcassonne", 2, []byte(`{}`), nil, now, now))
}
