package service

import (
	"context"

	"github.com/webmafia/tumladan/internal/match/dto"
)

// ListActiveTurnTimers reads compact persisted snapshots without loading players
// or activity history. The caller follows the match IDs to page through them.
func (s *Service) ListActiveTurnTimers(ctx context.Context, afterID string, limit int) ([]dto.MatchResponse, error) {
	matches, err := s.repo.ListActiveTurnTimers(ctx, afterID, limit)
	if err != nil {
		return nil, err
	}

	snapshots := make([]dto.MatchResponse, 0, len(matches))
	for _, match := range matches {
		snapshots = append(snapshots, matchToResponse(match, nil))
	}
	return snapshots, nil
}
