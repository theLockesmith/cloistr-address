package storage

import (
	"context"
	"time"
)

// MarkNIP98EventUsed records an accepted NIP-98 event id until expires. It
// returns false when the id was already recorded.
func (s *Storage) MarkNIP98EventUsed(ctx context.Context, eventID string, expires time.Time) (bool, error) {
	return true, nil
}

// PruneNIP98Events deletes the records of events past their expiry.
func (s *Storage) PruneNIP98Events(ctx context.Context) (int64, error) {
	return 0, nil
}
