package store

import "context"

// ExecForTest runs a statement with $1 placeholders on the store's database.
func (s *Store) ExecForTest(query string, args ...any) error {
	_, err := s.db.DB.ExecContext(context.Background(), query, args...)
	return err
}
