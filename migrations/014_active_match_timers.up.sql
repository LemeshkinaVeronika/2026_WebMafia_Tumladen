CREATE INDEX IF NOT EXISTS idx_matches_active_turn_timers
    ON matches(id)
    WHERE status = 'active';
