package storage

import (
	"context"
	"fmt"
	"time"
)

// MarkNIP98EventUsed records an accepted NIP-98 event id until expires
// (migration 017). It returns false when the id was already recorded; of
// concurrent calls for one id, exactly one gets true.
func (s *Storage) MarkNIP98EventUsed(ctx context.Context, eventID string, expires time.Time) (bool, error) {
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO nip98_used_events (event_id, expires_at)
		VALUES ($1, $2)
		ON CONFLICT (event_id) DO NOTHING
	`, eventID, expires)
	if err != nil {
		return false, fmt.Errorf("record nip98 event: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("record nip98 event: %w", err)
	}
	return n == 1, nil
}

// PruneNIP98Events deletes the records of events past their expiry; such an
// event fails the time check anyway.
func (s *Storage) PruneNIP98Events(ctx context.Context) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM nip98_used_events WHERE expires_at < NOW()`)
	if err != nil {
		return 0, fmt.Errorf("prune nip98 events: %w", err)
	}
	return res.RowsAffected()
}
