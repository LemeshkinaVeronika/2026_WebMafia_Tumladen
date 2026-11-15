package service

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"testing"
	"time"

	carcassonne "github.com/webmafia/tumladan/internal/game/carcassonne/service"
	gameService "github.com/webmafia/tumladan/internal/game/service"
	"github.com/webmafia/tumladan/internal/model"
	"github.com/webmafia/tumladan/internal/room/dto"
)

type settingsRepositoryStub struct {
	IRepository
	room         model.Room
	participants []model.RoomParticipant
}

func (r *settingsRepositoryStub) UpdateSettings(_ context.Context, _ string, update func(*model.Room, []model.RoomParticipant) error) (*model.Room, []model.RoomParticipant, error) {
	room := r.room
	if err := update(&room, r.participants); err != nil {
		return nil, nil, err
	}
	r.room = room
	return &room, r.participants, nil
}

func TestSettingsPatchPreservesOmittedValuesAndAppliesExplicitValues(t *testing.T) {
	for _, test := range []struct {
		name     string
		patch    dto.UpdateRoomSettingsServiceRequest
		private  bool
		settings string
	}{
		{"omitted settings", dto.UpdateRoomSettingsServiceRequest{Name: settingsPointer("Renamed")}, true, `{"turnTimeSeconds":120,"bots":[{"difficulty":"hard"}],"expansions":["inns_and_cathedrals"]}`},
		{"false privacy", dto.UpdateRoomSettingsServiceRequest{IsPrivate: settingsPointer(false)}, false, `{"turnTimeSeconds":120,"bots":[{"difficulty":"hard"}],"expansions":["inns_and_cathedrals"]}`},
		{"zero timer", dto.UpdateRoomSettingsServiceRequest{Settings: json.RawMessage(`{"turnTimeSeconds":0}`)}, true, `{"turnTimeSeconds":0,"bots":[{"difficulty":"hard"}],"expansions":["inns_and_cathedrals"]}`},
		{"empty bots", dto.UpdateRoomSettingsServiceRequest{Settings: json.RawMessage(`{"bots":[]}`)}, true, `{"turnTimeSeconds":120,"expansions":["inns_and_cathedrals"]}`},
		{"empty expansions", dto.UpdateRoomSettingsServiceRequest{Settings: json.RawMessage(`{"expansions":[]}`)}, true, `{"turnTimeSeconds":120,"bots":[{"difficulty":"hard"}]}`},
		{"full snapshot remains accepted", dto.UpdateRoomSettingsServiceRequest{Name: settingsPointer("Full room"), IsPrivate: settingsPointer(false), GameType: settingsPointer("carcassonne"), MaxPlayers: settingsPointer(5), Settings: json.RawMessage(`{"turnTimeSeconds":60,"bots":[{"difficulty":"medium"}],"expansions":["inns_and_cathedrals"]}`)}, false, `{"turnTimeSeconds":60,"bots":[{"difficulty":"medium"}],"expansions":["inns_and_cathedrals"]}`},
	} {
		t.Run(test.name, func(t *testing.T) {
			svc, repo := settingsTestService(t)
			test.patch.ActorID, test.patch.RoomID = "owner", "room"
			response, err := svc.UpdateRoomSettings(t.Context(), test.patch)
			if err != nil {
				t.Fatal(err)
			}
			if response.IsPrivate != test.private || response.MaxPlayers != 5 || response.GameType != "carcassonne" {
				t.Fatalf("updated room = %#v", response)
			}
			if test.patch.Name != nil && response.Name != *test.patch.Name {
				t.Fatalf("name = %q, want %q", response.Name, *test.patch.Name)
			}
			var got, want any
			_ = json.Unmarshal(repo.room.Settings, &got)
			_ = json.Unmarshal([]byte(test.settings), &want)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("settings = %s, want %s", repo.room.Settings, test.settings)
			}
		})
	}
}

func TestSettingsPatchRejectsInvalidResultWithoutChanges(t *testing.T) {
	for _, test := range []struct {
		name   string
		patch  dto.UpdateRoomSettingsServiceRequest
		status model.RoomStatus
		want   error
	}{
		{"unauthorized", dto.UpdateRoomSettingsServiceRequest{ActorID: "other", IsPrivate: settingsPointer(false)}, model.RoomStatusWaiting, ErrForbidden},
		{"playing", dto.UpdateRoomSettingsServiceRequest{}, model.RoomStatusPlaying, ErrRoomSettingsLocked},
		{"max players zero", dto.UpdateRoomSettingsServiceRequest{MaxPlayers: settingsPointer(0)}, model.RoomStatusWaiting, ErrInvalidMaxPlayers},
		{"expansion needed for six", dto.UpdateRoomSettingsServiceRequest{MaxPlayers: settingsPointer(6), Settings: json.RawMessage(`{"expansions":[]}`)}, model.RoomStatusWaiting, ErrInvalidMaxPlayers},
		{"capacity counts current humans and bots", dto.UpdateRoomSettingsServiceRequest{MaxPlayers: settingsPointer(2), Settings: json.RawMessage(`{"bots":[{"difficulty":"easy"},{"difficulty":"hard"}]}`)}, model.RoomStatusWaiting, ErrMaxPlayersLessThanParticipants},
		{"unknown settings field", dto.UpdateRoomSettingsServiceRequest{Settings: json.RawMessage(`{"turnTimeSecond":60}`)}, model.RoomStatusWaiting, ErrInvalidRoomSettings},
		{"unknown bot field", dto.UpdateRoomSettingsServiceRequest{Settings: json.RawMessage(`{"bots":[{"difficulty":"easy","cheat":true}]}`)}, model.RoomStatusWaiting, ErrInvalidRoomSettings},
		{"null settings", dto.UpdateRoomSettingsServiceRequest{Settings: json.RawMessage(`null`)}, model.RoomStatusWaiting, ErrInvalidRoomSettings},
		{"null field", dto.UpdateRoomSettingsServiceRequest{Settings: json.RawMessage(`{"turnTimeSeconds":null}`)}, model.RoomStatusWaiting, ErrInvalidRoomSettings},
		{"null bots", dto.UpdateRoomSettingsServiceRequest{Settings: json.RawMessage(`{"bots":null}`)}, model.RoomStatusWaiting, ErrInvalidRoomSettings},
		{"null bot", dto.UpdateRoomSettingsServiceRequest{Settings: json.RawMessage(`{"bots":[null]}`)}, model.RoomStatusWaiting, ErrInvalidRoomSettings},
		{"null difficulty", dto.UpdateRoomSettingsServiceRequest{Settings: json.RawMessage(`{"bots":[{"difficulty":null}]}`)}, model.RoomStatusWaiting, ErrInvalidRoomSettings},
		{"invalid timer", dto.UpdateRoomSettingsServiceRequest{Settings: json.RawMessage(`{"turnTimeSeconds":-1}`)}, model.RoomStatusWaiting, ErrInvalidRoomSettings},
		{"empty name", dto.UpdateRoomSettingsServiceRequest{Name: settingsPointer("")}, model.RoomStatusWaiting, ErrInvalidRoomName},
	} {
		t.Run(test.name, func(t *testing.T) {
			svc, repo := settingsTestService(t)
			repo.room.Status = test.status
			before := repo.room
			if test.patch.ActorID == "" {
				test.patch.ActorID = "owner"
			}
			test.patch.RoomID = "room"
			if _, err := svc.UpdateRoomSettings(t.Context(), test.patch); !errors.Is(err, test.want) {
				t.Fatalf("UpdateRoomSettings() error = %v, want %v", err, test.want)
			}
			if !reflect.DeepEqual(repo.room, before) {
				t.Fatal("invalid patch modified the persisted room")
			}
		})
	}
}

func settingsTestService(t *testing.T) (*Service, *settingsRepositoryStub) {
	t.Helper()
	engine, err := carcassonne.NewEngine()
	if err != nil {
		t.Fatal(err)
	}
	registry, err := gameService.NewRegistry(engine)
	if err != nil {
		t.Fatal(err)
	}
	repo := &settingsRepositoryStub{
		room: model.Room{
			ID: "room", Name: "Room", OwnerActorID: "owner", Status: model.RoomStatusWaiting,
			IsPrivate: true, MaxPlayers: 5, GameType: "carcassonne", CreatedAt: time.Now(),
			Settings: model.JSONB(`{"turnTimeSeconds":120,"bots":[{"difficulty":"hard"}],"expansions":["inns_and_cathedrals"]}`),
		},
		participants: []model.RoomParticipant{{ActorID: "owner", ActorType: model.ActorTypeUser}},
	}
	return New(repo, gameService.NewFacade(registry)), repo
}

func settingsPointer[T any](value T) *T { return &value }
