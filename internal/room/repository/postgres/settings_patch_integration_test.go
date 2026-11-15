package postgres_test

import (
	"database/sql"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	carcassonne "github.com/webmafia/tumladan/internal/game/carcassonne/service"
	gameService "github.com/webmafia/tumladan/internal/game/service"
	"github.com/webmafia/tumladan/internal/room/dto"
	roomPostgres "github.com/webmafia/tumladan/internal/room/repository/postgres"
	roomService "github.com/webmafia/tumladan/internal/room/service"
)

func TestSettingsPatchIntegrationConcurrentIndependentChanges(t *testing.T) {
	for _, test := range []struct {
		name       string
		first      dto.UpdateRoomSettingsServiceRequest
		second     dto.UpdateRoomSettingsServiceRequest
		private    bool
		finalState string
	}{
		{"privacy and zero timer", dto.UpdateRoomSettingsServiceRequest{IsPrivate: settingsIntegrationPointer(true)}, dto.UpdateRoomSettingsServiceRequest{Settings: json.RawMessage(`{"turnTimeSeconds":0}`)}, true,
			`{"turnTimeSeconds":0,"bots":[{"difficulty":"hard"}],"expansions":["inns_and_cathedrals"]}`},
		{"empty bots and timer", dto.UpdateRoomSettingsServiceRequest{Settings: json.RawMessage(`{"bots":[]}`)}, dto.UpdateRoomSettingsServiceRequest{Settings: json.RawMessage(`{"turnTimeSeconds":60}`)}, false,
			`{"turnTimeSeconds":60,"expansions":["inns_and_cathedrals"]}`},
		{"expansions and bots", dto.UpdateRoomSettingsServiceRequest{Settings: json.RawMessage(`{"expansions":[]}`)}, dto.UpdateRoomSettingsServiceRequest{Settings: json.RawMessage(`{"bots":[{"difficulty":"medium"}]}`)}, false,
			`{"turnTimeSeconds":120,"bots":[{"difficulty":"medium"}]}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			db := roomHistoryIntegrationDB(t)
			fixture := seedRoomHistory(t, db)
			execRoomHistorySQL(t, db, `UPDATE rooms SET max_players = 5, settings = '{"turnTimeSeconds":120,"bots":[{"difficulty":"hard"}],"expansions":["inns_and_cathedrals"]}' WHERE id = $1`, fixture.roomID)
			firstService, secondService := newSettingsIntegrationService(t, db), newSettingsIntegrationService(t, db)

			// Keep both writers waiting on the same row. A read-before-lock merge
			// would give both requests the old snapshot and lose one of the edits.
			lock, err := db.BeginTx(t.Context(), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Rollback()
			if _, err := lock.ExecContext(t.Context(), `SELECT id FROM rooms WHERE id = $1 FOR UPDATE`, fixture.roomID); err != nil {
				t.Fatal(err)
			}
			errorsCh := make(chan error, 2)
			for _, writer := range []struct {
				service *roomService.Service
				patch   dto.UpdateRoomSettingsServiceRequest
			}{{firstService, test.first}, {secondService, test.second}} {
				writer.patch.ActorID, writer.patch.RoomID = fixture.match.Players[0].ActorID, fixture.roomID
				go func() {
					_, err := writer.service.UpdateRoomSettings(t.Context(), writer.patch)
					errorsCh <- err
				}()
			}
			waitForSettingsWriters(t, db, 2)
			if err := lock.Commit(); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err := <-errorsCh; err != nil {
					t.Fatal(err)
				}
			}

			room, err := roomPostgres.New(db).GetByID(t.Context(), fixture.roomID)
			if err != nil {
				t.Fatal(err)
			}
			var got, want any
			_ = json.Unmarshal(room.Settings, &got)
			_ = json.Unmarshal([]byte(test.finalState), &want)
			if room.IsPrivate != test.private || !reflect.DeepEqual(got, want) {
				t.Fatalf("final room private=%v settings=%s; want %v %s", room.IsPrivate, room.Settings, test.private, test.finalState)
			}
		})
	}
}

func TestSettingsPatchIntegrationValidationRollsBackAllFields(t *testing.T) {
	for _, test := range []struct {
		name   string
		status string
		patch  dto.UpdateRoomSettingsServiceRequest
		want   error
	}{
		{"unauthorized", "waiting", dto.UpdateRoomSettingsServiceRequest{ActorID: uuid.NewString()}, roomService.ErrForbidden},
		{"already playing", "playing", dto.UpdateRoomSettingsServiceRequest{}, roomService.ErrRoomSettingsLocked},
		{"invalid resulting expansion limit", "waiting", dto.UpdateRoomSettingsServiceRequest{MaxPlayers: settingsIntegrationPointer(6), Settings: json.RawMessage(`{"expansions":[]}`)}, roomService.ErrInvalidMaxPlayers},
		{"capacity includes bots and humans", "waiting", dto.UpdateRoomSettingsServiceRequest{MaxPlayers: settingsIntegrationPointer(2), Settings: json.RawMessage(`{"bots":[{"difficulty":"easy"},{"difficulty":"hard"}]}`)}, roomService.ErrMaxPlayersLessThanParticipants},
	} {
		t.Run(test.name, func(t *testing.T) {
			db := roomHistoryIntegrationDB(t)
			fixture := seedRoomHistory(t, db)
			execRoomHistorySQL(t, db, `UPDATE rooms SET status = $2, max_players = 5, settings = '{"turnTimeSeconds":120,"expansions":["inns_and_cathedrals"]}' WHERE id = $1`, fixture.roomID, test.status)
			repo := roomPostgres.New(db)
			before, err := repo.GetByID(t.Context(), fixture.roomID)
			if err != nil {
				t.Fatal(err)
			}
			if test.patch.ActorID == "" {
				test.patch.ActorID = fixture.match.Players[0].ActorID
			}
			test.patch.RoomID, test.patch.Name, test.patch.IsPrivate = fixture.roomID, settingsIntegrationPointer("Must roll back"), settingsIntegrationPointer(true)
			if _, err := newSettingsIntegrationService(t, db).UpdateRoomSettings(t.Context(), test.patch); !errors.Is(err, test.want) {
				t.Fatalf("UpdateRoomSettings() error = %v, want %v", err, test.want)
			}
			after, err := repo.GetByID(t.Context(), fixture.roomID)
			if err != nil || !reflect.DeepEqual(before, after) {
				t.Fatalf("failed patch changed room: before=%#v after=%#v error=%v", before, after, err)
			}
		})
	}
}

func TestSettingsPatchIntegrationCapacityUsesParticipantsAfterLock(t *testing.T) {
	db := roomHistoryIntegrationDB(t)
	fixture := seedRoomHistory(t, db)
	execRoomHistorySQL(t, db, `UPDATE rooms SET settings = '{"turnTimeSeconds":120}' WHERE id = $1`, fixture.roomID)
	lock, err := db.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Rollback()
	if _, err := lock.ExecContext(t.Context(), `SELECT id FROM rooms WHERE id = $1 FOR UPDATE`, fixture.roomID); err != nil {
		t.Fatal(err)
	}
	if _, err := lock.ExecContext(t.Context(), `INSERT INTO room_participants (room_id, actor_id, actor_type, display_name) VALUES ($1, $2, 'guest', 'New guest')`, fixture.roomID, uuid.NewString()); err != nil {
		t.Fatal(err)
	}
	svc := newSettingsIntegrationService(t, db)
	errCh := make(chan error, 1)
	go func() {
		_, err := svc.UpdateRoomSettings(t.Context(), dto.UpdateRoomSettingsServiceRequest{
			ActorID: fixture.match.Players[0].ActorID, RoomID: fixture.roomID,
			Settings: json.RawMessage(`{"bots":[{"difficulty":"easy"}]}`),
		})
		errCh <- err
	}()
	waitForSettingsWriters(t, db, 1)
	if err := lock.Commit(); err != nil {
		t.Fatal(err)
	}
	if err := <-errCh; !errors.Is(err, roomService.ErrMaxPlayersLessThanParticipants) {
		t.Fatalf("UpdateRoomSettings() error = %v, want current participant capacity error", err)
	}
	room, err := roomPostgres.New(db).GetByID(t.Context(), fixture.roomID)
	if err != nil || string(room.Settings) != `{"turnTimeSeconds": 120}` {
		t.Fatalf("invalid capacity patch persisted: room=%#v error=%v", room, err)
	}
}

func newSettingsIntegrationService(t *testing.T, db *sql.DB) *roomService.Service {
	t.Helper()
	engine, err := carcassonne.NewEngine()
	if err != nil {
		t.Fatal(err)
	}
	registry, err := gameService.NewRegistry(engine)
	if err != nil {
		t.Fatal(err)
	}
	return roomService.New(roomPostgres.New(db), gameService.NewFacade(registry))
}

func waitForSettingsWriters(t *testing.T, db *sql.DB, expected int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var waiting int
		if err := db.QueryRowContext(t.Context(), `
			SELECT COUNT(*) FROM pg_stat_activity
			WHERE application_name = current_schema() AND wait_event_type = 'Lock'
		`).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting >= expected {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%d settings writers did not wait on the locked room", expected)
}

func settingsIntegrationPointer[T any](value T) *T { return &value }
