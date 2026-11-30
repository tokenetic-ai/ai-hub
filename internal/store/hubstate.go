package store

import (
	"database/sql"
	"errors"
)

// HubState is a small fact about this AI Hub (hub_state); ok is false when
// it was never set.
func (s *ChatStore) HubState(key string) (value string, ok bool, err error) {
	err = s.Db.QueryRow(`SELECT value FROM hub_state WHERE key = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return value, err == nil, err
}

// SetHubState sets a fact.
func (s *ChatStore) SetHubState(key, value string) error {
	_, err := s.Db.Exec(`INSERT INTO hub_state (key, value, updated_at) VALUES (?, ?, ?)
		ON CONFLICT(key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`, key, value, NowMs())
	return err
}
