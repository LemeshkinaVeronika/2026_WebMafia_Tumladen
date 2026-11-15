package dto

import (
	"bytes"
	"encoding/json"
	"errors"

	"github.com/webmafia/tumladan/internal/model"
)

type CreateRoomRequest struct {
	Name      string `json:"name"`
	IsPrivate bool   `json:"isPrivate"`
}

type ActorRequest struct {
	ID          string `json:"id"`
	Type        string `json:"type"`
	DisplayName string `json:"displayName"`
}

type CreateRoomServiceRequest struct {
	Actor     ActorRequest `json:"actor"`
	Name      string       `json:"name"`
	IsPrivate bool         `json:"isPrivate"`
}

type JoinRoomRequest struct {
	Actor  ActorRequest `json:"actor"`
	RoomID string       `json:"roomId"`
}

type LeaveRoomRequest struct {
	ActorID string `json:"actorId"`
	RoomID  string `json:"roomId"`
}

type UpdateRoomSettingsRequest struct {
	RoomID     string          `json:"roomId"`
	Name       *string         `json:"name,omitempty"`
	IsPrivate  *bool           `json:"isPrivate,omitempty"`
	GameType   *string         `json:"gameType,omitempty"`
	MaxPlayers *int            `json:"maxPlayers,omitempty"`
	Settings   json.RawMessage `json:"settings,omitempty"`
}

func (r *UpdateRoomSettingsRequest) UnmarshalJSON(data []byte) error {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(data, &fields); err != nil {
		return err
	}
	if fields == nil {
		return errors.New("room settings patch must be an object")
	}
	for _, value := range fields {
		if bytes.Equal(bytes.TrimSpace(value), []byte("null")) {
			return errors.New("room settings patch fields cannot be null")
		}
	}
	type request UpdateRoomSettingsRequest
	var decoded request
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&decoded); err != nil {
		return err
	}
	*r = UpdateRoomSettingsRequest(decoded)
	return nil
}

type UpdateRoomSettingsServiceRequest struct {
	ActorID    string          `json:"actorId"`
	RoomID     string          `json:"roomId"`
	Name       *string         `json:"name,omitempty"`
	IsPrivate  *bool           `json:"isPrivate,omitempty"`
	GameType   *string         `json:"gameType,omitempty"`
	MaxPlayers *int            `json:"maxPlayers,omitempty"`
	Settings   json.RawMessage `json:"settings,omitempty"`
}

type StartRoomRequest struct {
	ActorID string `json:"actorId"`
	RoomID  string `json:"roomId"`
}

type RoomResponse struct {
	ID             string                `json:"id"`
	Name           string                `json:"name"`
	IsPrivate      bool                  `json:"isPrivate"`
	InviteCode     *string               `json:"inviteCode,omitempty"`
	OwnerActorID   string                `json:"ownerActorId"`
	OwnerActorType string                `json:"ownerActorType"`
	Status         string                `json:"status"`
	GameType       string                `json:"gameType"`
	MaxPlayers     int                   `json:"maxPlayers"`
	Settings       json.RawMessage       `json:"settings,omitempty"`
	CanStart       bool                  `json:"canStart"`
	PlayersCount   int                   `json:"playersCount"`
	Participants   []ParticipantResponse `json:"participants,omitempty"`
	CreatedAt      string                `json:"createdAt"`
	UpdatedAt      string                `json:"updatedAt"`
}

type ParticipantResponse struct {
	ActorID       string `json:"actorId"`
	ActorType     string `json:"actorType"`
	DisplayName   string `json:"displayName"`
	BotDifficulty string `json:"botDifficulty,omitempty"`
	JoinedAt      string `json:"joinedAt"`
}

type ListPublicRoomsResponse struct {
	Rooms []RoomResponse `json:"rooms"`
}

type GetRoomByInviteCodeResponse struct {
	Room RoomResponse `json:"room"`
}

type FinishRoomMatchRequest struct {
	ActorID              *string                   `json:"actorId,omitempty"`
	RoomID               string                    `json:"roomId"`
	Reason               string                    `json:"reason"`
	GameState            json.RawMessage           `json:"gameState,omitempty"`
	Result               json.RawMessage           `json:"result,omitempty"`
	ExpectedStateVersion *int                      `json:"-"`
	ActionReceipt        *model.MatchActionReceipt `json:"-"`
	Activities           []model.MatchActivity     `json:"-"`
}

type DeleteRoomRequest struct {
	ActorID string `json:"actorId"`
	RoomID  string `json:"roomId"`
}
type KickParticipantRequest struct {
	ActorID       string `json:"actorId"`
	RoomID        string `json:"roomId"`
	TargetActorID string `json:"targetActorId"`
}
