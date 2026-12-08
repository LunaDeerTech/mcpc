package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

type LunaUpdate struct {
	ID, Target, State, Message string
	StartedAt                  time.Time
}

// Only the most recent attempt is retained for a device.
func (s *Store) LastLunaUpdate(ctx context.Context, lunaID string) (LunaUpdate, error) {
	var u LunaUpdate
	var started int64
	err := s.db.QueryRowContext(ctx, `SELECT request_id,target_version,state,message,started_at FROM luna_updates WHERE luna_id=?`, lunaID).
		Scan(&u.ID, &u.Target, &u.State, &u.Message, &started)
	if errors.Is(err, sql.ErrNoRows) {
		return LunaUpdate{}, nil
	}
	u.StartedAt = time.Unix(started, 0)
	return u, err
}

// Compare the previously observed operation and installed version so two
// tabs, a reconnect, or a simultaneous revocation cannot start a stale job.
func (s *Store) TryStartLunaUpdate(ctx context.Context, lunaID, current, previousID, id, target string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `INSERT INTO luna_updates(luna_id, request_id, target_version, state, started_at)
		SELECT id,?,?,'updating',? FROM lunas WHERE id=? AND version=? AND revoked=0
		ON CONFLICT(luna_id) DO UPDATE SET request_id=excluded.request_id,target_version=excluded.target_version,
			state='updating',message='',started_at=excluded.started_at
		WHERE luna_updates.request_id=? AND luna_updates.state!='updating'`,
		id, target, time.Now().Unix(), lunaID, current, previousID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (s *Store) FinishLunaUpdate(ctx context.Context, lunaID, id, state, message string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE luna_updates SET state=?,message=? WHERE luna_id=? AND request_id=? AND state IN ('updating','unconfirmed')`,
		state, message, lunaID, id)
	return err
}

// A local installer can report a rollback after the target briefly connected.
// Require the matching job and the reporting process's version to still be
// current in the database, so a delayed receipt cannot erase newer evidence.
func (s *Store) ReportLunaUpdateFailure(ctx context.Context, lunaID, id, reportedVersion, message string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE luna_updates SET state='failed',message=?
		WHERE luna_id=? AND request_id=? AND EXISTS (
			SELECT 1 FROM lunas WHERE id=? AND version=? AND revoked=0 AND public_key!=''
		) AND (state IN ('updating','unconfirmed') OR (state='succeeded' AND target_version!=?))`,
		message, lunaID, id, lunaID, reportedVersion, reportedVersion)
	return err
}
