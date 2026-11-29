package state

import (
	"context"
	"database/sql"
	"errors"
)

// LatestSequence returns the committed event position for an authorized
// workspace without changing any agent's brief cursor.
func (s *Store) LatestSequence(ctx context.Context, workspace string) (int64, error) {
	if !validIdentifier(workspace) {
		return 0, problem(400, "valid workspace is required")
	}
	var sequence int64
	err := s.db.QueryRowContext(ctx, s.bind(`SELECT seq FROM qw_state_workspace WHERE workspace = ?`), workspace).Scan(&sequence)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return sequence, err
}
