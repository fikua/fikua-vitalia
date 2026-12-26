package store

import (
	"context"
	"fmt"
	"time"
)

// Cutoffs are the moments before which personal data has expired.
type Cutoffs struct {
	Technical time.Time // webhook events, adapter calls and denied logins
	Activity  time.Time // granted logins, and physicians without activity
}

// Expired counts rows per table.
type Expired struct {
	WebhookEvents, AdapterCalls, LoginEvents, Enrollments, Practitioners int64
}

// Conditions shared by the count and the deletes. Timestamps are stored as
// RFC 3339 text with a variable number of decimals, which does not sort as
// text: always compare them as timestamptz.
const (
	expiredWebhooks = `received_at::timestamptz < ?`
	expiredCalls    = `at::timestamptz < ?`
	// Technical cutoff first, then the activity one.
	expiredLogins = `((outcome <> '` + LoginGranted + `' AND at::timestamptz < ?) OR at::timestamptz < ?)`

	// Activity of physician p: registered, a granted login, or a change in an
	// enrolment. The adapter's updated_at dates the change; a refresh that
	// changes nothing only moves synced_at, which counts just when the adapter
	// gave no date.
	inactivePractitioner = `GREATEST(
		p.created_at::timestamptz,
		(SELECT max(l.at::timestamptz) FROM login_events l
			WHERE l.practitioner_id = p.id AND l.outcome = '` + LoginGranted + `'),
		(SELECT max(GREATEST(e.created_at::timestamptz,
				COALESCE(NULLIF(e.adapter_updated_at, ''), e.synced_at)::timestamptz,
				NULLIF(e.invalidated_at, '')::timestamptz))
			FROM enrollments e WHERE e.practitioner_id = p.id)
	) < ?`
)

// CountExpired reports what a clean-up would delete, and deletes nothing. The
// logs of an inactive physician go with them, so they count at any age.
func (s *Store) CountExpired(ctx context.Context, c Cutoffs) (Expired, error) {
	var e Expired
	err := s.db.QueryRowContext(ctx, `
		WITH gone AS (SELECT p.id FROM practitioners p WHERE `+inactivePractitioner+`),
		     gone_enrollments AS (SELECT id FROM enrollments WHERE practitioner_id IN (SELECT id FROM gone))
		SELECT
			(SELECT count(*) FROM webhook_events WHERE `+expiredWebhooks+` OR enrollment_id IN (SELECT id FROM gone_enrollments)),
			(SELECT count(*) FROM adapter_calls WHERE `+expiredCalls+` OR enrollment_id IN (SELECT id FROM gone_enrollments)),
			(SELECT count(*) FROM login_events WHERE `+expiredLogins+` OR practitioner_id IN (SELECT id FROM gone)),
			(SELECT count(*) FROM gone_enrollments),
			(SELECT count(*) FROM gone)`,
		c.Activity, c.Technical, c.Technical, c.Technical, c.Activity).
		Scan(&e.WebhookEvents, &e.AdapterCalls, &e.LoginEvents, &e.Enrollments, &e.Practitioners)
	if err != nil {
		return Expired{}, fmt.Errorf("count expired data: %w", err)
	}
	return e, nil
}

// DeleteExpiredLogs deletes the expired webhook events, adapter calls and
// logins, in one transaction.
func (s *Store) DeleteExpiredLogs(ctx context.Context, c Cutoffs) (Expired, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Expired{}, err
	}
	defer tx.Rollback()

	var e Expired
	steps := []struct {
		what, query string
		args        []any
		n           *int64
	}{
		{"webhook events", `DELETE FROM webhook_events WHERE ` + expiredWebhooks, []any{c.Technical}, &e.WebhookEvents},
		{"adapter calls", `DELETE FROM adapter_calls WHERE ` + expiredCalls, []any{c.Technical}, &e.AdapterCalls},
		{"login events", `DELETE FROM login_events WHERE ` + expiredLogins, []any{c.Technical, c.Activity}, &e.LoginEvents},
	}
	for _, st := range steps {
		res, err := tx.ExecContext(ctx, st.query, st.args...)
		if err != nil {
			return Expired{}, fmt.Errorf("delete expired %s: %w", st.what, err)
		}
		*st.n, _ = res.RowsAffected()
	}
	if err := tx.Commit(); err != nil {
		return Expired{}, fmt.Errorf("delete expired logs: %w", err)
	}
	return e, nil
}

// MarkRegistered dates the physician's registration now: HR registered them
// again. It returns ErrNotFound when there is no such practitioner.
func (s *Store) MarkRegistered(ctx context.Context, id int64) error {
	res, err := s.db.ExecContext(ctx, `UPDATE practitioners SET created_at = ? WHERE id = ?`, ts(s.now()), id)
	if err != nil {
		return fmt.Errorf("mark practitioner registered: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// InactivePractitioners returns the ids of the physicians without activity
// since the cutoff.
func (s *Store) InactivePractitioners(ctx context.Context, since time.Time) ([]int64, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT p.id FROM practitioners p WHERE `+inactivePractitioner+` ORDER BY p.id`, since)
	if err != nil {
		return nil, fmt.Errorf("list inactive practitioners: %w", err)
	}
	defer rows.Close()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan inactive practitioner: %w", err)
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// DeleteInactivePractitioner deletes a physician like DeletePractitioner, but
// only if they still have no activity since the cutoff: it reports false when
// they do, or when they are already gone. beforeCommit runs last; its error
// undoes the delete. The row lock does not stop every writer (a sign-in only
// adds a login event): the caller must keep them out (enrollment.HoldCleanUp).
func (s *Store) DeleteInactivePractitioner(ctx context.Context, id int64, since time.Time, beforeCommit func(context.Context, Practitioner) error) (bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()

	// Lock first and check in a second statement: a check in the locking one
	// would not see what was committed while it waited.
	if _, err := tx.ExecContext(ctx, `SELECT 1 FROM practitioners WHERE id = ? FOR UPDATE`, id); err != nil {
		return false, fmt.Errorf("lock practitioner: %w", err)
	}
	var inactive bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM practitioners p WHERE p.id = ? AND `+inactivePractitioner+`)`,
		id, since).Scan(&inactive); err != nil {
		return false, fmt.Errorf("check practitioner activity: %w", err)
	}
	if !inactive {
		return false, nil
	}
	p, err := s.scanPractitioner(tx.QueryRowContext(ctx, practitionerSelect+` WHERE id = ?`, id))
	if err != nil {
		return false, err
	}
	if err := s.deletePractitioner(ctx, tx, id); err != nil {
		return false, err
	}
	if err := beforeCommit(ctx, p); err != nil {
		return false, err
	}
	return true, tx.Commit()
}
