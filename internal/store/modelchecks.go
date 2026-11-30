package store

import (
	"database/sql"
	"errors"
	"time"
)

// SaveModelCheck keeps a capability check's result (JSON) for a launch
// config, replacing an earlier one.
func (s *ChatStore) SaveModelCheck(hash, instance string, result []byte, build string, at time.Time) error {
	_, err := s.Db.Exec(`INSERT INTO model_checks (conf_hash, instance, result, build, checked_at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(conf_hash) DO UPDATE SET instance = excluded.instance, result = excluded.result, build = excluded.build, checked_at = excluded.checked_at`,
		hash, instance, string(result), build, at.Unix())
	return err
}

// ModelCheck is a launch config's last capability check; ok is false when
// it was never checked.
func (s *ChatStore) ModelCheck(hash string) (result []byte, ok bool, err error) {
	var r string
	err = s.Db.QueryRow(`SELECT result FROM model_checks WHERE conf_hash = ?`, hash).Scan(&r)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	return []byte(r), true, nil
}

// PruneModelChecks forgets checks older than before (configs long gone).
func (s *ChatStore) PruneModelChecks(before time.Time) error {
	_, err := s.Db.Exec(`DELETE FROM model_checks WHERE checked_at < ?`, before.Unix())
	return err
}
