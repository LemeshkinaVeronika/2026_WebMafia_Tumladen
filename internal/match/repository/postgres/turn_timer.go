package postgres

import (
	"context"
	"fmt"

	"github.com/webmafia/tumladan/internal/model"
)

// ListActiveTurnTimers returns only the persisted data needed to restore turn
// timers. Pagination avoids loading every active game's board and history.
func (r *Repository) ListActiveTurnTimers(ctx context.Context, afterID string, limit int) ([]model.Match, error) {
	const op = "match.repository.postgres.ListActiveTurnTimers"
	if limit <= 0 {
		return nil, fmt.Errorf("[%s]: limit must be positive", op)
	}

	rows, err := r.db.QueryContext(ctx, `
		SELECT id, room_id, game_type, created_at, updated_at,
		       jsonb_build_object(
		           'version', game_state->'version',
		           'phase', game_state->'phase',
		           'turnNumber', game_state->'turnNumber',
		           'turnStartedAt', game_state->'turnStartedAt',
		           'currentPlayerId', game_state->'currentPlayerId',
		           'settings', jsonb_build_object('turnTimeSeconds', game_state#>'{settings,turnTimeSeconds}')
		       )
		FROM matches
		WHERE status = 'active'
		  AND ($1 = '' OR id > NULLIF($1, '')::UUID)
		  AND game_state->>'phase' IN ('place_tile', 'place_meeple')
		  AND jsonb_typeof(game_state->'currentPlayerId') = 'string'
		  AND game_state->>'currentPlayerId' <> ''
		  AND jsonb_typeof(game_state#>'{settings,turnTimeSeconds}') = 'number'
		  AND game_state#>'{settings,turnTimeSeconds}' > '0'::JSONB
		ORDER BY id
		LIMIT $2
	`, afterID, limit)
	if err != nil {
		return nil, fmt.Errorf("[%s]: query failed: %w", op, err)
	}
	defer rows.Close()

	matches := make([]model.Match, 0)
	for rows.Next() {
		match := model.Match{Status: model.MatchStatusActive}
		if err := rows.Scan(&match.ID, &match.RoomID, &match.GameType, &match.CreatedAt, &match.UpdatedAt, &match.GameState); err != nil {
			return nil, fmt.Errorf("[%s]: scan failed: %w", op, err)
		}
		matches = append(matches, match)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("[%s]: iterate failed: %w", op, err)
	}
	return matches, nil
}
