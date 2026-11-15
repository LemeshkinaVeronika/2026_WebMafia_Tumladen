package ws

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/centrifugal/centrifuge"
	"github.com/go-chi/chi/v5"
	gameService "github.com/webmafia/tumladan/internal/game/service"
	matchDTO "github.com/webmafia/tumladan/internal/match/dto"
	matchService "github.com/webmafia/tumladan/internal/match/service"
	"github.com/webmafia/tumladan/internal/middleware"
	"github.com/webmafia/tumladan/internal/model"
	roomDTO "github.com/webmafia/tumladan/internal/room/dto"
	roomService "github.com/webmafia/tumladan/internal/room/service"
	wsticket "github.com/webmafia/tumladan/internal/ws_ticket/service"
	"github.com/webmafia/tumladan/pkg/logger"
)

const (
	roomHistorySize = 32
	roomHistoryTTL  = 3 * time.Minute
)

var disconnectKicked = centrifuge.Disconnect{
	Code:   4500,
	Reason: "kicked",
}

type Handler struct {
	roomService       *roomService.Service
	matchService      *matchService.Service
	ticketService     *wsticket.Service
	games             *gameService.Facade
	node              *centrifuge.Node
	registry          *Registry
	turnTimers        *turnTimerManager
	logger            logger.Logger
	websocketHandler  http.Handler
	httpStreamHandler http.Handler
	sseHandler        http.Handler
	emulationHandler  http.Handler
	redisShard        *centrifuge.RedisShard
}

type RedisConfig struct {
	Address        string
	KeyPrefix      string
	ConnectTimeout time.Duration
}

type MessageHandler struct {
	roomService  *roomService.Service
	matchService *matchService.Service
	games        *gameService.Facade
	node         *centrifuge.Node
	registry     *Registry
	turnTimers   *turnTimerManager
	logger       logger.Logger
}

type PublicMatchState struct {
	ID                  string                           `json:"id"`
	RoomID              string                           `json:"roomId"`
	GameType            string                           `json:"gameType"`
	Status              string                           `json:"status"`
	ServerTime          string                           `json:"serverTime"`
	GameState           json.RawMessage                  `json:"gameState"`
	Result              json.RawMessage                  `json:"result,omitempty"`
	TerminationReason   *string                          `json:"terminationReason,omitempty"`
	TerminatedByActorID *string                          `json:"terminatedByActorId,omitempty"`
	TerminatedAt        *string                          `json:"terminatedAt,omitempty"`
	Players             []matchDTO.MatchPlayerResponse   `json:"players"`
	CreatedAt           string                           `json:"createdAt"`
	UpdatedAt           string                           `json:"updatedAt"`
	Events              []gameService.GameEvent          `json:"events,omitempty"`
	RecentActions       []matchDTO.MatchActivityResponse `json:"recentActions"`
}

type PrivateMatchState struct {
	IsYourTurn bool `json:"isYourTurn"`
}

func NewHandler(
	roomService *roomService.Service,
	matchService *matchService.Service,
	ticketService *wsticket.Service,
	games *gameService.Facade,
	cors middleware.CORSConfig,
	redisConfig RedisConfig,
	logger logger.Logger,
) (*Handler, error) {
	node, err := centrifuge.New(centrifuge.Config{})
	if err != nil {
		return nil, err
	}

	redisShard, err := centrifuge.NewRedisShard(node, centrifuge.RedisShardConfig{
		Address:        redisConfig.Address,
		ClientName:     "tumladan-realtime",
		ConnectTimeout: redisConfig.ConnectTimeout,
	})
	if err != nil {
		return nil, err
	}
	broker, err := centrifuge.NewRedisBroker(node, centrifuge.RedisBrokerConfig{
		Prefix: redisConfig.KeyPrefix + ":centrifuge",
		Shards: []*centrifuge.RedisShard{redisShard},
	})
	if err != nil {
		redisShard.Close()
		return nil, err
	}
	presence, err := centrifuge.NewRedisPresenceManager(node, centrifuge.RedisPresenceManagerConfig{
		Prefix:            redisConfig.KeyPrefix + ":centrifuge",
		Shards:            []*centrifuge.RedisShard{redisShard},
		EnableUserMapping: func(string) bool { return true },
	})
	if err != nil {
		redisShard.Close()
		return nil, err
	}
	node.SetBroker(broker)
	node.SetPresenceManager(presence)

	h := &Handler{
		roomService:   roomService,
		matchService:  matchService,
		ticketService: ticketService,
		games:         games,
		node:          node,
		registry:      NewRegistry(),
		logger:        logger,
		redisShard:    redisShard,
	}
	h.turnTimers = newTurnTimerManager(matchService, logger)
	h.turnTimers.SetApplyCallback(func(ctx context.Context, roomID string, matchState *matchDTO.MatchResponse) {
		messageHandler := &MessageHandler{
			roomService:  h.roomService,
			matchService: h.matchService,
			games:        h.games,
			node:         h.node,
			registry:     h.registry,
			turnTimers:   h.turnTimers,
			logger:       h.logger,
		}
		messageHandler.broadcastMatchState(ctx, roomID, matchState)
		if matchState.Status == string(model.MatchStatusFinished) {
			h.turnTimers.stopMatch(roomID, matchState.ID)
			messageHandler.broadcastKnownMatchFinished(ctx, roomID, matchState)
			return
		}
		h.turnTimers.Schedule(matchState)
	})

	h.node.OnConnecting(h.onConnecting)
	h.node.OnConnect(h.onConnect)

	h.websocketHandler = h.wrapTransportHandler(centrifuge.NewWebsocketHandler(node, centrifuge.WebsocketConfig{
		CheckOrigin: websocketOriginCheck(cors),
	}))
	h.httpStreamHandler = h.wrapTransportHandler(centrifuge.NewHTTPStreamHandler(node, centrifuge.HTTPStreamConfig{}))
	h.sseHandler = h.wrapTransportHandler(centrifuge.NewSSEHandler(node, centrifuge.SSEConfig{}))
	h.emulationHandler = h.wrapTransportHandler(centrifuge.NewEmulationHandler(node, centrifuge.EmulationConfig{}))

	return h, nil
}

func websocketOriginCheck(cors middleware.CORSConfig) func(r *http.Request) bool {
	return func(r *http.Request) bool {
		origin := r.Header.Get("Origin")
		if origin == "" {
			return true
		}
		return middleware.IsOriginAllowed(origin, cors.AllowedOrigins)
	}
}

func (h *Handler) Run() error {
	return h.node.Run()
}

func (h *Handler) RunTurnTimerRecovery(ctx context.Context, interval time.Duration) {
	h.turnTimers.RunRecovery(ctx, interval)
}

func (h *Handler) Shutdown(ctx context.Context) error {
	timerErr := h.turnTimers.Shutdown(ctx)
	nodeErr := h.node.Shutdown(ctx)
	if h.redisShard != nil {
		h.redisShard.Close()
	}
	return errors.Join(timerErr, nodeErr)
}

func (h *Handler) RegisterRoutes(r chi.Router) {
	r.Handle("/ws", h.websocketHandler)
	r.Handle("/connection/websocket", h.websocketHandler)
	r.Handle("/connection/http_stream", h.httpStreamHandler)
	r.Handle("/connection/sse", h.sseHandler)
	r.Handle("/connection/emulation", h.emulationHandler)
}

func (h *Handler) wrapTransportHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		session, handshake, err := h.authenticate(r)
		if err != nil {
			http.Error(w, "invalid ticket", http.StatusUnauthorized)
			return
		}

		ctx := context.WithValue(r.Context(), authSessionContextKey{}, session)
		ctx = context.WithValue(ctx, ticketHandshakeContextKey{}, handshake)
		ctx = centrifuge.SetCredentials(ctx, &centrifuge.Credentials{
			UserID: session.Actor.ID,
		})

		go func(ctx context.Context, handshake *ticketHandshake) {
			<-ctx.Done()
			handshake.Release(h.ticketService.Release)
		}(ctx, handshake)

		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (h *Handler) authenticate(r *http.Request) (model.AuthSession, *ticketHandshake, error) {
	ticketValue := r.URL.Query().Get("ticket")
	if ticketValue == "" {
		return model.AuthSession{}, nil, errors.New("missing ticket")
	}

	session, err := h.ticketService.Reserve(ticketValue)
	if err != nil {
		return model.AuthSession{}, nil, err
	}

	return session, newTicketHandshake(ticketValue), nil
}

func (h *Handler) onConnecting(ctx context.Context, _ centrifuge.ConnectEvent) (centrifuge.ConnectReply, error) {
	session, ok := authSessionFromContext(ctx)
	if !ok {
		return centrifuge.ConnectReply{}, centrifuge.ErrorUnauthorized
	}

	data, err := json.Marshal(map[string]any{
		"actorId":     session.Actor.ID,
		"displayName": session.Actor.DisplayName,
		"actorType":   session.Actor.Type,
	})
	if err != nil {
		return centrifuge.ConnectReply{}, err
	}

	return centrifuge.ConnectReply{
		Context: ctx,
		Credentials: &centrifuge.Credentials{
			UserID: session.Actor.ID,
		},
		Data: data,
	}, nil
}

func (h *Handler) onConnect(client *centrifuge.Client) {
	session, ok := authSessionFromContext(client.Context())
	if !ok {
		client.Disconnect()
		return
	}

	handshake, ok := ticketHandshakeFromContext(client.Context())
	if !ok || handshake.Ticket() == "" {
		client.Disconnect()
		return
	}

	if err := handshake.Commit(h.ticketService.Commit); err != nil {
		client.Disconnect()
		return
	}

	h.registry.Add(client, session.Actor)

	messageHandler := &MessageHandler{
		roomService:  h.roomService,
		matchService: h.matchService,
		games:        h.games,
		node:         h.node,
		registry:     h.registry,
		turnTimers:   h.turnTimers,
		logger:       h.logger,
	}

	client.OnSubscribe(func(e centrifuge.SubscribeEvent, cb centrifuge.SubscribeCallback) {
		cb(centrifuge.SubscribeReply{}, centrifuge.ErrorPermissionDenied)
	})

	client.OnMessage(func(e centrifuge.MessageEvent) {
		messageHandler.HandleMessage(client, e.Data)
	})

	client.OnDisconnect(func(e centrifuge.DisconnectEvent) {
		messageHandler.OnDisconnect(client, e)
	})
}

func (h *MessageHandler) HandleMessage(client *centrifuge.Client, message []byte) {
	locked := h.registry.WithClientLock(client.ID(), func(state *ConnectionState) {
		var msg ClientMessage
		if err := json.Unmarshal(message, &msg); err != nil {
			h.sendError(client, ErrorInvalidPayload, "invalid message format")
			return
		}

		ctx := client.Context()

		switch msg.Type {
		case "join_room":
			h.handleJoinRoom(ctx, state, msg.Payload)
		case "leave_room":
			h.handleLeaveRoom(ctx, state, msg.Payload)
		case "update_room_settings":
			h.handleUpdateRoomSettings(ctx, state, msg.Payload)
		case "start_room":
			h.handleStartRoom(ctx, state, msg.Payload)
		case "match_action":
			h.handleMatchAction(ctx, state, msg.Payload)
		case "leave_match":
			h.handleLeaveMatch(ctx, state, msg.Payload)
		case "delete_room":
			h.handleDeleteRoom(ctx, state, msg.Payload)
		case "kick_participant":
			h.handleKickParticipant(ctx, state, msg.Payload)
		default:
			h.sendError(client, ErrorInvalidPayload, "unsupported message type")
		}
	})

	if !locked {
		h.loggerFromContext(client.Context()).With("clientID", client.ID()).Warnf("message ignored for unknown client")
	}
}

func (h *MessageHandler) OnDisconnect(client *centrifuge.Client, event centrifuge.DisconnectEvent) {
	h.loggerFromContext(client.Context()).With(
		"clientID", client.ID(),
		"code", event.Disconnect.Code,
		"reason", event.Disconnect.Reason,
	).Warnf("websocket client disconnected")

	state, ok := h.registry.Remove(client.ID())
	if !ok {
		h.loggerFromContext(client.Context()).With("clientID", client.ID()).Warnf("disconnect for unknown client")
		return
	}

	if state.RoomID != "" && !h.registry.HasLocalClientForActor(state.RoomID, state.Actor.ID) {
		disconnectCtx, cancel := context.WithTimeout(context.WithoutCancel(client.Context()), 5*time.Second)
		defer cancel()
		presence, err := h.node.PresenceStats(roomPrivateChannel(state.RoomID, state.Actor.ID))
		if err != nil {
			h.loggerFromContext(disconnectCtx).With("roomID", state.RoomID, "actorID", state.Actor.ID, "error", err).Warnf("load distributed presence failed")
			return
		}
		if presence.NumClients > 0 {
			return
		}

		if err := h.roomService.MarkActorDisconnectedInActiveMatch(disconnectCtx, state.RoomID, state.Actor.ID); err != nil {
			h.loggerFromContext(disconnectCtx).With("roomID", state.RoomID, "actorID", state.Actor.ID, "error", err).Warnf("mark actor disconnected failed")
			return
		}

		h.broadcastActiveMatchStateIfExists(disconnectCtx, state.RoomID)
	}
}

func (h *MessageHandler) handleJoinRoom(ctx context.Context, state *ConnectionState, payload any) {
	if state == nil || state.Client == nil {
		return
	}

	client := state.Client
	raw, err := json.Marshal(payload)
	if err != nil {
		h.sendError(client, ErrorInvalidPayload, "invalid payload")
		return
	}

	var p JoinRoomPayload
	if err := json.Unmarshal(raw, &p); err != nil || p.RoomID == "" {
		h.sendError(client, ErrorInvalidPayload, "invalid roomId")
		return
	}

	actor := state.Actor
	previousRoomID := state.RoomID
	leftPreviousRoom := false

	if previousRoomID == p.RoomID {
		if err := h.roomService.MarkActorReconnectedInActiveMatch(ctx, p.RoomID, actor.ID); err != nil {
			h.loggerFromContext(ctx).With("roomID", p.RoomID, "actorID", actor.ID, "error", err).Warnf("mark actor reconnected failed")
		} else {
			h.broadcastActiveMatchStateIfExists(ctx, p.RoomID)
		}

		roomState, err := h.roomService.GetRoomState(ctx, p.RoomID)
		if err != nil {
			h.sendError(client, ErrorInternal, "failed to load room")
			return
		}

		h.broadcastRoomState(ctx, p.RoomID, roomState)
		h.sendActiveMatchStateIfExists(ctx, state, p.RoomID)
		return
	}

	if previousRoomID != "" && previousRoomID != p.RoomID {
		previousRoomState, err := h.roomService.GetRoomState(ctx, previousRoomID)
		if err != nil {
			h.sendError(client, ErrorInternal, "failed to load previous room")
			return
		}

		if previousRoomState.Status == string(model.RoomStatusPlaying) {
			h.sendError(client, ErrorForbidden, "cannot switch rooms during active match")
			return
		}

		if err := h.roomService.LeaveRoom(ctx, roomDTO.LeaveRoomRequest{
			ActorID: actor.ID,
			RoomID:  previousRoomID,
		}); err != nil {
			h.sendError(client, ErrorInternal, "failed to leave previous room")
			return
		}

		h.unsubscribeFromRoom(client, previousRoomID, actor.ID)
		h.registry.SetRoom(state, "")
		leftPreviousRoom = true

		previousRoomState, err = h.roomService.GetRoomState(ctx, previousRoomID)
		if err == nil {
			h.broadcastRoomState(ctx, previousRoomID, previousRoomState)
		}
	}

	roomState, err := h.roomService.JoinRoom(ctx, roomDTO.JoinRoomRequest{
		Actor: roomDTO.ActorRequest{
			ID:          actor.ID,
			Type:        string(actor.Type),
			DisplayName: actor.DisplayName,
		},
		RoomID: p.RoomID,
	})
	if err != nil {
		if leftPreviousRoom && previousRoomID != "" {
			rollbackRoomState, rollbackErr := h.roomService.JoinRoom(ctx, roomDTO.JoinRoomRequest{
				Actor: roomDTO.ActorRequest{
					ID:          actor.ID,
					Type:        string(actor.Type),
					DisplayName: actor.DisplayName,
				},
				RoomID: previousRoomID,
			})
			if rollbackErr == nil {
				if err := h.subscribeToRoom(client, previousRoomID, actor.ID); err == nil {
					h.registry.SetRoom(state, previousRoomID)
					h.broadcastRoomState(ctx, previousRoomID, rollbackRoomState)
				}
			}
		}

		code := ErrorInternal
		message := "failed to join room"
		switch {
		case errors.Is(err, roomService.ErrRoomFull):
			code = ErrorRoomFull
			message = "room is full"
		case errors.Is(err, roomService.ErrRoomNotFound):
			code = ErrorRoomNotFound
			message = "room not found"
		case errors.Is(err, roomService.ErrRoomNotJoinable):
			code = ErrorRoomNotJoinable
			message = "room is not joinable"
		}

		h.sendError(client, code, message)
		return
	}

	if err := h.subscribeToRoom(client, p.RoomID, actor.ID); err != nil {
		_ = h.roomService.LeaveRoom(ctx, roomDTO.LeaveRoomRequest{
			ActorID: actor.ID,
			RoomID:  p.RoomID,
		})

		if leftPreviousRoom && previousRoomID != "" {
			rollbackRoomState, rollbackErr := h.roomService.JoinRoom(ctx, roomDTO.JoinRoomRequest{
				Actor: roomDTO.ActorRequest{
					ID:          actor.ID,
					Type:        string(actor.Type),
					DisplayName: actor.DisplayName,
				},
				RoomID: previousRoomID,
			})
			if rollbackErr == nil && h.subscribeToRoom(client, previousRoomID, actor.ID) == nil {
				h.registry.SetRoom(state, previousRoomID)
				h.broadcastRoomState(ctx, previousRoomID, rollbackRoomState)
			}
		}

		h.sendError(client, ErrorInternal, "failed to subscribe to room stream")
		return
	}

	h.registry.SetRoom(state, p.RoomID)
	if err := h.roomService.MarkActorReconnectedInActiveMatch(ctx, p.RoomID, actor.ID); err != nil {
		h.loggerFromContext(ctx).With("roomID", p.RoomID, "actorID", actor.ID, "error", err).Warnf("mark actor reconnected failed")
	} else {
		h.broadcastActiveMatchStateIfExists(ctx, p.RoomID)
	}

	h.broadcastRoomState(ctx, p.RoomID, roomState)
	h.sendActiveMatchStateIfExists(ctx, state, p.RoomID)
}

func (h *MessageHandler) handleLeaveRoom(ctx context.Context, state *ConnectionState, payload any) {
	if state == nil || state.Client == nil {
		return
	}

	client := state.Client
	raw, err := json.Marshal(payload)
	if err != nil {
		h.sendError(client, ErrorInvalidPayload, "invalid payload")
		return
	}

	var p LeaveRoomPayload
	if err := json.Unmarshal(raw, &p); err != nil || p.RoomID == "" {
		h.sendError(client, ErrorInvalidPayload, "invalid leave room payload")
		return
	}

	if state.RoomID != p.RoomID {
		h.sendError(client, ErrorForbidden, "not in room")
		return
	}

	roomState, err := h.roomService.GetRoomState(ctx, p.RoomID)
	if err != nil {
		code := ErrorInternal
		message := "failed to load room"
		if errors.Is(err, roomService.ErrRoomNotFound) {
			code = ErrorRoomNotFound
			message = "room not found"
		}

		h.sendError(client, code, message)
		return
	}

	if roomState.Status == string(model.RoomStatusPlaying) {
		h.sendError(client, ErrorForbidden, "cannot leave room during active match")
		return
	}

	if err := h.roomService.LeaveRoom(ctx, roomDTO.LeaveRoomRequest{
		ActorID: state.Actor.ID,
		RoomID:  p.RoomID,
	}); err != nil {
		h.sendError(client, ErrorInternal, "failed to leave room")
		return
	}

	h.sendServerMessage(client, ServerMessage{
		Type: "room_left",
		Payload: map[string]string{
			"roomId": p.RoomID,
		},
	})

	h.unsubscribeFromRoom(client, p.RoomID, state.Actor.ID)
	h.registry.SetRoom(state, "")

	if roomState, err = h.roomService.GetRoomState(ctx, p.RoomID); err != nil {
		h.loggerFromContext(ctx).With("roomID", p.RoomID, "error", err).Warnf("failed to load room after leave")
		return
	}

	h.broadcastRoomState(ctx, p.RoomID, roomState)
}

func (h *MessageHandler) handleUpdateRoomSettings(ctx context.Context, state *ConnectionState, payload any) {
	if state == nil || state.Client == nil {
		return
	}

	client := state.Client
	raw, err := json.Marshal(payload)
	if err != nil {
		h.sendError(client, ErrorInvalidPayload, "invalid payload")
		return
	}

	var p UpdateRoomSettingsPayload
	if err := json.Unmarshal(raw, &p); err != nil || p.RoomID == "" {
		h.sendError(client, ErrorInvalidPayload, "invalid room settings payload")
		return
	}

	roomState, err := h.roomService.UpdateRoomSettings(
		ctx,
		roomDTO.UpdateRoomSettingsServiceRequest{
			ActorID:    state.Actor.ID,
			RoomID:     p.RoomID,
			Name:       p.Name,
			IsPrivate:  p.IsPrivate,
			GameType:   p.GameType,
			MaxPlayers: p.MaxPlayers,
			Settings:   p.Settings,
		},
	)
	if err != nil {
		code := ErrorInternal
		message := "failed to update room settings"
		switch {
		case errors.Is(err, roomService.ErrForbidden):
			code = ErrorForbidden
			message = "forbidden"
		case errors.Is(err, roomService.ErrRoomNotFound):
			code = ErrorRoomNotFound
			message = "room not found"
		case errors.Is(err, roomService.ErrInvalidRoomName),
			errors.Is(err, roomService.ErrInvalidGameType),
			errors.Is(err, roomService.ErrInvalidMaxPlayers),
			errors.Is(err, roomService.ErrInvalidRoomSettings),
			errors.Is(err, roomService.ErrMaxPlayersLessThanParticipants),
			errors.Is(err, roomService.ErrRoomSettingsLocked):
			code = ErrorInvalidPayload
			message = err.Error()
		}

		h.sendError(client, code, message)
		return
	}

	h.broadcastRoomState(ctx, p.RoomID, roomState)
}

func (h *MessageHandler) handleStartRoom(ctx context.Context, state *ConnectionState, payload any) {
	if state == nil || state.Client == nil {
		return
	}

	client := state.Client
	raw, err := json.Marshal(payload)
	if err != nil {
		h.sendError(client, ErrorInvalidPayload, "invalid payload")
		return
	}

	var p StartRoomPayload
	if err := json.Unmarshal(raw, &p); err != nil || p.RoomID == "" {
		h.sendError(client, ErrorInvalidPayload, "invalid start room payload")
		return
	}

	roomState, err := h.roomService.StartRoom(ctx, roomDTO.StartRoomRequest{
		ActorID: state.Actor.ID,
		RoomID:  p.RoomID,
	})
	if err != nil {
		code := ErrorInternal
		message := "failed to start room"
		switch {
		case errors.Is(err, roomService.ErrForbidden):
			code = ErrorForbidden
			message = "forbidden"
		case errors.Is(err, roomService.ErrRoomNotFound):
			code = ErrorRoomNotFound
			message = "room not found"
		case errors.Is(err, roomService.ErrNotEnoughPlayers), errors.Is(err, roomService.ErrRoomNotReady):
			code = ErrorInvalidPayload
			message = err.Error()
		}

		h.sendError(client, code, message)
		return
	}

	h.broadcastRoomState(ctx, p.RoomID, roomState)

	matchState, err := h.matchService.GetActiveByRoomID(ctx, p.RoomID)
	if err != nil {
		h.sendError(client, ErrorInternal, "failed to load started match")
		return
	}

	if matchState.Status == string(model.MatchStatusFinished) {
		h.broadcastMatchState(ctx, p.RoomID, matchState)
		h.turnTimers.Stop(p.RoomID)
		h.broadcastMatchFinished(ctx, p.RoomID)
		return
	}

	h.broadcastMatchState(ctx, p.RoomID, matchState)
	if matchState.Status == string(model.MatchStatusFinished) {
		h.turnTimers.Stop(p.RoomID)
		h.broadcastMatchFinished(ctx, p.RoomID)
		return
	}
	h.turnTimers.Schedule(matchState)
}

func (h *MessageHandler) broadcastRoomState(ctx context.Context, roomID string, roomState any) {
	msg, err := json.Marshal(ServerMessage{
		Type:    "room_state",
		Payload: roomState,
	})
	if err != nil {
		h.loggerFromContext(ctx).With("roomID", roomID, "error", err).Warnf("marshal room state failed")
		return
	}

	h.publish(ctx, roomChannel(roomID), msg)
}

func (h *MessageHandler) sendMatchState(state *ConnectionState, matchState *matchDTO.MatchResponse) {
	if state == nil || state.Client == nil {
		return
	}

	client := state.Client
	h.sendServerMessage(client, ServerMessage{
		Type:    "match_state",
		Payload: h.publicMatchStatePayload(client.Context(), matchState),
	})
	h.sendServerMessage(client, ServerMessage{
		Type:    "match_private_state",
		Payload: h.privateMatchStatePayload(client.Context(), matchState, state.Actor.ID),
	})
}

func (h *MessageHandler) sendMatchStateWithLifecycle(state *ConnectionState, matchState *matchDTO.MatchResponse) {
	if state == nil || state.Client == nil || matchState == nil {
		return
	}

	h.sendMatchState(state, matchState)
	if matchState.Status == string(model.MatchStatusFinished) {
		h.turnTimers.stopMatch(matchState.RoomID, matchState.ID)
		h.sendServerMessage(state.Client, ServerMessage{
			Type:    "match_finished",
			Payload: h.matchFinishedPayload(state.Client.Context(), matchState),
		})
		return
	}
	h.turnTimers.Schedule(matchState)
}

func (h *MessageHandler) broadcastMatchState(ctx context.Context, roomID string, matchState *matchDTO.MatchResponse) {
	h.broadcastMatchEvent(ctx, roomID, "match_state", h.publicMatchStatePayload(ctx, matchState))
	h.broadcastPrivateMatchState(ctx, roomID, matchState)
}

func (h *MessageHandler) sendActiveMatchStateIfExists(ctx context.Context, state *ConnectionState, roomID string) {
	if state == nil || state.Client == nil {
		return
	}

	matchState, err := h.matchService.GetActiveByRoomID(ctx, roomID)
	if err != nil {
		if errors.Is(err, matchService.ErrMatchNotFound) {
			return
		}

		h.sendError(state.Client, ErrorInternal, "failed to load active match")
		return
	}

	h.turnTimers.Schedule(matchState)
	h.sendMatchState(state, matchState)
}

func (h *MessageHandler) broadcastActiveMatchStateIfExists(ctx context.Context, roomID string) {
	matchState, err := h.matchService.GetActiveByRoomID(ctx, roomID)
	if err != nil {
		if errors.Is(err, matchService.ErrMatchNotFound) {
			return
		}

		h.loggerFromContext(ctx).With("roomID", roomID, "error", err).Warnf("failed to load active match for broadcast")
		return
	}

	h.broadcastMatchState(ctx, roomID, matchState)
}

func (h *MessageHandler) broadcastMatchEvent(ctx context.Context, roomID, eventType string, matchState any) {
	msg, err := json.Marshal(ServerMessage{
		Type:    eventType,
		Payload: matchState,
	})
	if err != nil {
		h.loggerFromContext(ctx).With("roomID", roomID, "eventType", eventType, "error", err).Warnf("marshal match event failed")
		return
	}

	h.publish(ctx, matchChannel(roomID), msg)
}

func (h *MessageHandler) broadcastPrivateMatchState(ctx context.Context, roomID string, matchState *matchDTO.MatchResponse) {
	for _, actorID := range actorIDsForMatchState(matchState) {
		msg, err := json.Marshal(ServerMessage{
			Type:    "match_private_state",
			Payload: h.privateMatchStatePayload(ctx, matchState, actorID),
		})
		if err != nil {
			h.loggerFromContext(ctx).With("roomID", roomID, "actorID", actorID, "error", err).Warnf("marshal private match state failed")
			continue
		}

		h.publish(ctx, roomPrivateChannel(roomID, actorID), msg)
	}
}

func (h *MessageHandler) handleMatchAction(ctx context.Context, state *ConnectionState, payload any) {
	if state == nil || state.Client == nil {
		return
	}

	client := state.Client
	raw, err := json.Marshal(payload)
	if err != nil {
		h.sendError(client, ErrorInvalidPayload, "invalid payload")
		return
	}

	var p MatchActionPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		h.sendError(client, ErrorInvalidPayload, "invalid match action payload")
		return
	}
	if p.ActionID == "" {
		h.sendError(client, ErrorInvalidPayload, "match action requires actionId")
		return
	}
	if len(p.ActionID) > 128 || p.RoomID == "" || p.ExpectedMatchID == "" || p.Action == "" ||
		p.ExpectedTurnNumber < 1 || p.ExpectedPhase == "" || p.ExpectedStateVersion < 1 {
		h.sendMatchActionResult(client, MatchActionResultPayload{
			ActionID: p.ActionID,
			Status:   string(model.MatchActionStatusRejected),
			Error: &ErrorPayload{
				Code:    ErrorInvalidPayload,
				Message: "invalid match action payload",
			},
		})
		return
	}
	if state.RoomID != p.RoomID {
		// Do not acknowledge the command: on reconnect join_room and the queued
		// action can briefly cross in flight, and the client will safely retry it.
		h.sendError(client, ErrorForbidden, "not in room")
		return
	}

	result, err := h.matchService.ApplyAction(ctx, matchDTO.ApplyMatchActionRequest{
		ActionID:             p.ActionID,
		ActorID:              state.Actor.ID,
		RoomID:               p.RoomID,
		ExpectedMatchID:      p.ExpectedMatchID,
		Action:               p.Action,
		ExpectedTurnNumber:   p.ExpectedTurnNumber,
		ExpectedPhase:        p.ExpectedPhase,
		ExpectedStateVersion: p.ExpectedStateVersion,
		Payload:              marshalRawMessage(p.Payload),
	})
	accepted := result != nil && result.Status == string(model.MatchActionStatusAccepted)
	if err != nil && !accepted {
		code, message := matchActionError(err)
		if code == ErrorInternal {
			h.loggerFromContext(ctx).With("roomID", p.RoomID, "actionID", p.ActionID, "error", err).Warnf("apply match action failed; leaving command unacknowledged for retry")
			return
		}
		payload := MatchActionResultPayload{
			ActionID: p.ActionID,
			Status:   string(model.MatchActionStatusRejected),
			Error: &ErrorPayload{
				Code:    code,
				Message: message,
			},
		}
		if result != nil {
			payload.Status = result.Status
			payload.StateVersion = &result.StateVersion
			if result.ErrorCode != "" {
				payload.Error = &ErrorPayload{
					Code:    result.ErrorCode,
					Message: result.ErrorMessage,
				}
			}
		}
		h.sendMatchActionResult(client, payload)
		if result != nil && result.MatchState != nil {
			h.sendMatchStateWithLifecycle(state, result.MatchState)
		}
		return
	}
	if result == nil {
		h.loggerFromContext(ctx).With("roomID", p.RoomID, "actionID", p.ActionID).Warnf("match action returned no result; leaving command unacknowledged for retry")
		return
	}
	if result.MatchState == nil {
		h.loggerFromContext(ctx).With("roomID", p.RoomID, "actionID", p.ActionID, "error", err).Warnf("accepted match action returned no authoritative state; leaving command unacknowledged for retry")
		return
	}
	if err != nil {
		h.loggerFromContext(ctx).With("roomID", p.RoomID, "actionID", p.ActionID, "error", err).Warnf("match action accepted but state refresh failed")
	}

	stateVersion := result.StateVersion
	h.sendMatchActionResult(client, MatchActionResultPayload{
		ActionID:     p.ActionID,
		Status:       string(model.MatchActionStatusAccepted),
		StateVersion: &stateVersion,
	})
	if result.Replayed {
		if result.MatchState != nil {
			h.sendMatchStateWithLifecycle(state, result.MatchState)
		}
		return
	}

	matchState := result.MatchState
	h.broadcastMatchState(ctx, p.RoomID, matchState)
	if matchState.Status == string(model.MatchStatusFinished) {
		h.turnTimers.stopMatch(p.RoomID, matchState.ID)
		h.broadcastKnownMatchFinished(ctx, p.RoomID, matchState)
		return
	}
	h.turnTimers.Schedule(matchState)
}

func matchActionError(err error) (string, string) {
	switch {
	case errors.Is(err, matchService.ErrMatchNotFound):
		return ErrorMatchNotFound, "match not found"
	case errors.Is(err, matchService.ErrMatchNotActive):
		return ErrorMatchNotActive, "match is not active"
	case errors.Is(err, matchService.ErrInvalidMatchAction):
		return ErrorInvalidMatchAction, "invalid match action"
	case errors.Is(err, matchService.ErrNotYourTurn):
		return ErrorNotYourTurn, "not your turn"
	case errors.Is(err, matchService.ErrMatchStateConflict):
		return ErrorMatchStateConflict, "match state changed"
	case errors.Is(err, matchService.ErrActionIDConflict):
		return ErrorActionIDConflict, "action id was already used"
	default:
		return ErrorInternal, "failed to apply match action"
	}
}

func marshalRawMessage(v any) json.RawMessage {
	if v == nil {
		return json.RawMessage([]byte(`null`))
	}

	data, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage([]byte(`null`))
	}

	return json.RawMessage(data)
}

func (h *MessageHandler) handleLeaveMatch(ctx context.Context, state *ConnectionState, payload any) {
	if state == nil || state.Client == nil {
		return
	}

	client := state.Client
	raw, err := json.Marshal(payload)
	if err != nil {
		h.sendError(client, ErrorInvalidPayload, "invalid payload")
		return
	}

	var p LeaveMatchPayload
	if err := json.Unmarshal(raw, &p); err != nil || p.RoomID == "" {
		h.sendError(client, ErrorInvalidPayload, "invalid leave match payload")
		return
	}

	if err := h.roomService.LeaveActiveMatch(ctx, p.RoomID, state.Actor.ID); err != nil {
		code := ErrorInternal
		message := "failed to leave match"
		switch {
		case errors.Is(err, roomService.ErrForbidden):
			code = ErrorForbidden
			message = "forbidden"
		case errors.Is(err, roomService.ErrRoomNotFound):
			code = ErrorRoomNotFound
			message = "room not found"
		case errors.Is(err, roomService.ErrActiveMatchNotFound):
			code = ErrorMatchNotFound
			message = "active match not found"
		}

		h.sendError(client, code, message)
		return
	}

	h.turnTimers.Stop(p.RoomID)
	h.broadcastMatchFinished(ctx, p.RoomID)
	h.disconnectActorConnections(ctx, p.RoomID, state.Actor.ID)
}

func (h *MessageHandler) handleDeleteRoom(ctx context.Context, state *ConnectionState, payload any) {
	if state == nil || state.Client == nil {
		return
	}

	client := state.Client
	raw, err := json.Marshal(payload)
	if err != nil {
		h.sendError(client, ErrorInvalidPayload, "invalid payload")
		return
	}

	var p DeleteRoomPayload
	if err := json.Unmarshal(raw, &p); err != nil || p.RoomID == "" {
		h.sendError(client, ErrorInvalidPayload, "invalid delete room payload")
		return
	}

	roomState, err := h.roomService.GetRoomState(ctx, p.RoomID)
	if err != nil {
		h.sendError(client, ErrorRoomNotFound, "room not found")
		return
	}

	if roomState.OwnerActorID != state.Actor.ID {
		h.sendError(client, ErrorForbidden, "forbidden")
		return
	}

	if roomState.Status == string(model.RoomStatusPlaying) {
		if err := h.roomService.TerminateRoomMatch(ctx, p.RoomID, model.MatchTerminationReasonRoomDeleted); err == nil {
			h.turnTimers.Stop(p.RoomID)
			h.broadcastMatchFinished(ctx, p.RoomID)
		}
	}

	if err := h.roomService.DeleteRoom(ctx, roomDTO.DeleteRoomRequest{
		ActorID: state.Actor.ID,
		RoomID:  p.RoomID,
	}); err != nil {
		code := ErrorInternal
		message := "failed to delete room"
		switch {
		case errors.Is(err, roomService.ErrForbidden):
			code = ErrorForbidden
			message = "forbidden"
		case errors.Is(err, roomService.ErrRoomNotFound):
			code = ErrorRoomNotFound
			message = "room not found"
		}

		h.sendError(client, code, message)
		return
	}

	msg, err := json.Marshal(ServerMessage{
		Type: "room_deleted",
		Payload: map[string]string{
			"roomId": p.RoomID,
		},
	})
	if err != nil {
		h.loggerFromContext(ctx).With("roomID", p.RoomID, "error", err).Warnf("marshal room deleted failed")
		return
	}

	h.publish(ctx, roomChannel(p.RoomID), msg)
}

func (h *MessageHandler) handleKickParticipant(ctx context.Context, state *ConnectionState, payload any) {
	if state == nil || state.Client == nil {
		return
	}

	client := state.Client
	raw, err := json.Marshal(payload)
	if err != nil {
		h.sendError(client, ErrorInvalidPayload, "invalid payload")
		return
	}

	var p KickParticipantPayload
	if err := json.Unmarshal(raw, &p); err != nil || p.RoomID == "" || p.TargetActorID == "" {
		h.sendError(client, ErrorInvalidPayload, "invalid kick participant payload")
		return
	}

	roomState, err := h.roomService.KickParticipant(ctx, roomDTO.KickParticipantRequest{
		ActorID:       state.Actor.ID,
		RoomID:        p.RoomID,
		TargetActorID: p.TargetActorID,
	})
	if err != nil {
		code := ErrorInternal
		message := "failed to kick participant"
		switch {
		case errors.Is(err, roomService.ErrForbidden):
			code = ErrorForbidden
			message = "forbidden"
		case errors.Is(err, roomService.ErrRoomNotFound):
			code = ErrorRoomNotFound
			message = "room not found"
		case errors.Is(err, roomService.ErrParticipantNotFound):
			code = ErrorInvalidPayload
			message = "participant not found"
		case errors.Is(err, roomService.ErrCannotKickYourself):
			code = ErrorForbidden
			message = "cannot kick yourself"
		case errors.Is(err, roomService.ErrRoomModerationLocked):
			code = ErrorForbidden
			message = "room moderation is locked"
		}

		h.sendError(client, code, message)
		return
	}

	kickNotice, err := json.Marshal(ServerMessage{
		Type: "participant_kicked",
		Payload: ParticipantKickedPayload{
			Reason: "kicked_by_owner",
		},
	})
	if err != nil {
		h.loggerFromContext(ctx).With("roomID", p.RoomID, "actorID", p.TargetActorID, "error", err).Warnf("marshal participant kicked failed")
	} else {
		h.publishWithOptions(ctx, roomPrivateChannel(p.RoomID, p.TargetActorID), kickNotice, centrifuge.WithHistory(1, roomHistoryTTL))
	}

	h.disconnectActorConnections(ctx, p.RoomID, p.TargetActorID)

	h.broadcastRoomState(ctx, p.RoomID, roomState)
}

func (h *MessageHandler) subscribeToRoom(client *centrifuge.Client, roomID, actorID string) error {
	if err := client.Subscribe(roomChannel(roomID), centrifuge.WithRecovery(true), centrifuge.WithPositioning(true), centrifuge.WithEmitPresence(true)); err != nil {
		return err
	}
	if err := client.Subscribe(matchChannel(roomID), centrifuge.WithRecovery(true), centrifuge.WithPositioning(true), centrifuge.WithEmitPresence(true)); err != nil {
		client.Unsubscribe(roomChannel(roomID))
		return err
	}
	if err := client.Subscribe(roomPrivateChannel(roomID, actorID), centrifuge.WithRecovery(true), centrifuge.WithPositioning(true), centrifuge.WithEmitPresence(true)); err != nil {
		client.Unsubscribe(matchChannel(roomID))
		client.Unsubscribe(roomChannel(roomID))
		return err
	}
	return nil
}

func (h *MessageHandler) disconnectActorConnections(ctx context.Context, roomID, actorID string) {
	if err := h.node.Disconnect(actorID, centrifuge.WithCustomDisconnect(disconnectKicked)); err != nil {
		h.loggerFromContext(ctx).With("roomID", roomID, "actorID", actorID, "error", err).Warnf("disconnect actor connections failed")
	}
}

func (h *MessageHandler) unsubscribeFromRoom(client *centrifuge.Client, roomID, actorID string) {
	client.Unsubscribe(roomChannel(roomID))
	client.Unsubscribe(matchChannel(roomID))
	client.Unsubscribe(roomPrivateChannel(roomID, actorID))
}

func roomChannel(roomID string) string {
	return "room:" + roomID
}

func matchChannel(roomID string) string {
	return "match:" + roomID
}

func roomPrivateChannel(roomID, actorID string) string {
	return "room_private:" + roomID + ":" + actorID
}

func actorIDsForMatchState(matchState *matchDTO.MatchResponse) []string {
	if matchState == nil {
		return nil
	}

	actorIDs := make([]string, 0, len(matchState.Players))
	for _, player := range matchState.Players {
		if player.ActorID == "" {
			continue
		}
		actorIDs = append(actorIDs, player.ActorID)
	}

	return actorIDs
}

func modelMatchFromResponse(resp *matchDTO.MatchResponse) (*model.Match, []model.MatchPlayer) {
	match := &model.Match{
		ID:        resp.ID,
		RoomID:    resp.RoomID,
		GameType:  resp.GameType,
		Status:    model.MatchStatus(resp.Status),
		GameState: model.JSONB(resp.GameState),
		Result:    jsonbPtr(resp.Result),
		CreatedAt: parseTimeOrZero(resp.CreatedAt),
		UpdatedAt: parseTimeOrZero(resp.UpdatedAt),
	}

	if resp.TerminationReason != nil {
		reason := model.MatchTerminationReason(*resp.TerminationReason)
		match.TerminationReason = &reason
	}
	match.TerminatedByActorID = resp.TerminatedByActorID
	if resp.TerminatedAt != nil {
		terminatedAt := parseTimeOrZero(*resp.TerminatedAt)
		if !terminatedAt.IsZero() {
			match.TerminatedAt = &terminatedAt
		}
	}

	players := make([]model.MatchPlayer, 0, len(resp.Players))
	for _, player := range resp.Players {
		players = append(players, model.MatchPlayer{
			MatchID:       resp.ID,
			ActorID:       player.ActorID,
			ActorType:     model.ActorType(player.ActorType),
			DisplayName:   player.DisplayName,
			BotDifficulty: player.BotDifficulty,
			Seat:          player.Seat,
		})
	}

	return match, players
}

func parseTimeOrZero(value string) time.Time {
	if value == "" {
		return time.Time{}
	}

	parsed, err := time.Parse(time.RFC3339, value)
	if err != nil {
		return time.Time{}
	}

	return parsed
}

func jsonbPtr(raw json.RawMessage) *model.JSONB {
	if len(raw) == 0 || strings.TrimSpace(string(raw)) == "null" {
		return nil
	}

	value := model.JSONB(raw)
	return &value
}

func (h *MessageHandler) publicMatchStatePayload(ctx context.Context, matchState *matchDTO.MatchResponse) PublicMatchState {
	if matchState == nil {
		return PublicMatchState{}
	}

	match, players := modelMatchFromResponse(matchState)
	gameState, err := h.games.BuildPublicState(match, players)
	if err != nil {
		h.loggerFromContext(ctx).With("matchID", matchState.ID, "gameType", matchState.GameType, "error", err).Warnf("build public match state failed")
		gameState = matchState.GameState
	}

	return PublicMatchState{
		ID:                  matchState.ID,
		RoomID:              matchState.RoomID,
		GameType:            matchState.GameType,
		Status:              matchState.Status,
		ServerTime:          time.Now().UTC().Format(time.RFC3339Nano),
		GameState:           gameState,
		Result:              matchState.Result,
		TerminationReason:   matchState.TerminationReason,
		TerminatedByActorID: matchState.TerminatedByActorID,
		TerminatedAt:        matchState.TerminatedAt,
		Players:             matchState.Players,
		CreatedAt:           matchState.CreatedAt,
		UpdatedAt:           matchState.UpdatedAt,
		Events:              matchState.Events,
		RecentActions:       matchState.RecentActions,
	}
}

func (h *MessageHandler) privateMatchStatePayload(ctx context.Context, matchState *matchDTO.MatchResponse, actorID string) any {
	if matchState == nil {
		return PrivateMatchState{}
	}

	match, players := modelMatchFromResponse(matchState)
	privateState, err := h.games.BuildPrivateState(match, players, actorID)
	if err != nil {
		h.loggerFromContext(ctx).With("matchID", matchState.ID, "gameType", matchState.GameType, "actorID", actorID, "error", err).Warnf("build private match state failed")
		return PrivateMatchState{}
	}

	return json.RawMessage(privateState)
}

func (h *MessageHandler) broadcastMatchFinished(ctx context.Context, roomID string) {
	roomState, err := h.roomService.GetRoomState(ctx, roomID)
	if err == nil {
		h.broadcastRoomState(ctx, roomID, roomState)
	}

	matchState, err := h.matchService.GetLastByRoomID(ctx, roomID)
	if err == nil {
		h.broadcastMatchFinishedEvent(ctx, roomID, matchState)
	}
}

func (h *MessageHandler) broadcastKnownMatchFinished(
	ctx context.Context,
	roomID string,
	matchState *matchDTO.MatchResponse,
) {
	roomState, err := h.roomService.GetRoomState(ctx, roomID)
	if err == nil {
		h.broadcastRoomState(ctx, roomID, roomState)
	}
	h.broadcastMatchFinishedEvent(ctx, roomID, matchState)
}

func (h *MessageHandler) broadcastMatchFinishedEvent(ctx context.Context, roomID string, matchState *matchDTO.MatchResponse) {
	h.broadcastMatchEvent(ctx, roomID, "match_finished", h.matchFinishedPayload(ctx, matchState))
}

func (h *MessageHandler) matchFinishedPayload(ctx context.Context, matchState *matchDTO.MatchResponse) any {
	if matchState == nil {
		return emptyMatchFinishedPayload()
	}

	if len(matchState.Result) > 0 && strings.TrimSpace(string(matchState.Result)) != "null" {
		return matchFinishedResultPayload(matchState, matchState.Result)
	}

	match, players := modelMatchFromResponse(matchState)
	gameState, err := h.games.BuildPublicState(match, players)
	if err != nil {
		h.loggerFromContext(ctx).With("matchID", matchState.ID, "gameType", matchState.GameType, "error", err).Warnf("build finished match payload failed")
		return terminatedMatchFinishedPayload(matchState)
	}

	var publicState struct {
		Result json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(gameState, &publicState); err != nil || len(publicState.Result) == 0 || strings.TrimSpace(string(publicState.Result)) == "null" {
		return terminatedMatchFinishedPayload(matchState)
	}

	return matchFinishedResultPayload(matchState, publicState.Result)
}

func matchFinishedResultPayload(matchState *matchDTO.MatchResponse, result json.RawMessage) any {
	var payload map[string]any
	if err := json.Unmarshal(result, &payload); err != nil {
		return json.RawMessage(result)
	}

	payload["matchId"] = matchState.ID
	payload["roomId"] = matchState.RoomID
	addMatchTerminationMetadata(payload, matchState)
	return payload
}

func emptyMatchFinishedPayload() map[string]any {
	return map[string]any{
		"winners":     []string{},
		"finalScores": []any{},
	}
}

func terminatedMatchFinishedPayload(matchState *matchDTO.MatchResponse) map[string]any {
	payload := emptyMatchFinishedPayload()
	if matchState == nil {
		return payload
	}

	payload["matchId"] = matchState.ID
	payload["roomId"] = matchState.RoomID
	addMatchTerminationMetadata(payload, matchState)

	return payload
}

func addMatchTerminationMetadata(payload map[string]any, matchState *matchDTO.MatchResponse) {
	if matchState == nil {
		return
	}
	if matchState.TerminationReason != nil {
		payload["terminationReason"] = *matchState.TerminationReason
	}
	if matchState.TerminatedByActorID != nil {
		payload["terminatedByActorId"] = *matchState.TerminatedByActorID
	}
	if matchState.TerminatedAt != nil {
		payload["terminatedAt"] = *matchState.TerminatedAt
	}
}

func (h *Handler) NotifyMatchFinished(ctx context.Context, roomID string) {
	messageHandler := &MessageHandler{
		roomService:  h.roomService,
		matchService: h.matchService,
		games:        h.games,
		node:         h.node,
		registry:     h.registry,
		logger:       h.logger,
	}

	messageHandler.broadcastMatchFinished(ctx, roomID)
}

func (h *Handler) NotifyRoomState(ctx context.Context, roomID string) {
	messageHandler := &MessageHandler{
		roomService:  h.roomService,
		matchService: h.matchService,
		games:        h.games,
		node:         h.node,
		registry:     h.registry,
		logger:       h.logger,
	}

	roomState, err := h.roomService.GetRoomState(ctx, roomID)
	if err != nil {
		return
	}
	messageHandler.broadcastRoomState(ctx, roomID, roomState)
}

func (h *MessageHandler) sendServerMessage(client *centrifuge.Client, msg ServerMessage) {
	data, err := json.Marshal(msg)
	if err != nil {
		h.loggerFromContext(client.Context()).With("type", msg.Type, "error", err).Warnf("marshal server message failed")
		return
	}

	if err := client.Send(data); err != nil {
		h.loggerFromContext(client.Context()).With("clientID", client.ID(), "type", msg.Type, "error", err).Warnf("send server message failed")
	}
}

func (h *MessageHandler) sendError(client *centrifuge.Client, code, message string) {
	h.sendServerMessage(client, ServerMessage{
		Type: "error",
		Payload: ErrorPayload{
			Code:    code,
			Message: message,
		},
	})
}

func (h *MessageHandler) sendMatchActionResult(client *centrifuge.Client, payload MatchActionResultPayload) {
	h.sendServerMessage(client, ServerMessage{
		Type:    "match_action_result",
		Payload: payload,
	})
}

func (h *MessageHandler) publish(ctx context.Context, channel string, data []byte) {
	h.publishWithOptions(ctx, channel, data, centrifuge.WithHistory(roomHistorySize, roomHistoryTTL))
}

func (h *MessageHandler) publishWithOptions(ctx context.Context, channel string, data []byte, opts ...centrifuge.PublishOption) {
	if _, err := h.node.Publish(channel, data, opts...); err != nil {
		h.loggerFromContext(ctx).With("channel", channel, "error", err).Warnf("publish failed")
	}
}

func (h *MessageHandler) loggerFromContext(ctx context.Context) logger.Logger {
	return middleware.LoggerFromContextOr(ctx, h.logger)
}
