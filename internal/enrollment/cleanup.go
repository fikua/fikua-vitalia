package enrollment

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/fikua/fikua-vitalia/internal/audit"
	"github.com/fikua/fikua-vitalia/internal/directory"
	"github.com/fikua/fikua-vitalia/internal/store"
)

// Retention periods of the personal data (fikua-platform-iac#114). The ids in
// deleted_enrollments have none: they stop a late webhook from creating a
// deleted physician again.
const (
	TechnicalRetention = 30 * 24 * time.Hour // webhook events, adapter calls and denied logins
	ActivityRetention  = 90 * 24 * time.Hour // granted logins, and physicians without activity
)

// RetentionCutoffs returns the moments before which data has expired.
func RetentionCutoffs(now time.Time) store.Cutoffs {
	return store.Cutoffs{Technical: now.Add(-TechnicalRetention), Activity: now.Add(-ActivityRetention)}
}

// RunCleanUp cleans up now and then every interval, until ctx is done.
func (s *Service) RunCleanUp(ctx context.Context, interval time.Duration) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		s.CleanUp(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// CleanUp deletes the personal data whose retention period is over, as of
// s.Now. It runs once a day; a failure is logged and the next run tries again.
//
// It never calls the adapter: a process must not change EUDIStack without a
// person. The enrolment stays there, and the adapter hands it back if HR
// registers the physician again.
func (s *Service) CleanUp(ctx context.Context) {
	cutoffs := RetentionCutoffs(s.Now())
	logs, err := s.store.DeleteExpiredLogs(ctx, cutoffs)
	if err != nil {
		s.logger.Error("clean-up of expired logs failed", "err", err)
	}
	ids, err := s.store.InactivePractitioners(ctx, cutoffs.Activity)
	if err != nil {
		s.logger.Error("clean-up of inactive physicians failed", "err", err)
	}
	deleted, failed := 0, 0
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		ok, err := s.deleteInactive(ctx, id, cutoffs.Activity)
		if err != nil {
			failed++
			s.logger.Error("clean-up of an inactive physician failed; the next run tries again", "practitioner_id", id, "reason", failureReason(err))
			continue
		}
		if ok {
			deleted++
			audit.PractitionerDeleted(ctx, id, DeletedExpired)
		}
	}
	s.logger.Info("clean-up done", "webhook_events", logs.WebhookEvents, "adapter_calls", logs.AdapterCalls,
		"login_events", logs.LoginEvents, "practitioners", deleted, "practitioners_failed", failed)
}

func (s *Service) deleteInactive(ctx context.Context, id int64, since time.Time) (bool, error) {
	s.cleaning.Lock()
	defer s.cleaning.Unlock()
	return s.store.DeleteInactivePractitioner(ctx, id, since, s.deleteDirectoryUser)
}

// HoldCleanUp keeps the clean-up from deleting a physician until the returned
// function is called. Hold it from reading a physician to storing their
// activity, and never twice in the same call chain: that can deadlock.
func (s *Service) HoldCleanUp() (release func()) {
	s.cleaning.RLock()
	return s.cleaning.RUnlock
}

// deleteDirectoryUser deletes the physician's directory user, unless another
// physician has the same registration number.
func (s *Service) deleteDirectoryUser(ctx context.Context, p store.Practitioner) error {
	if s.Directory == nil {
		return nil
	}
	shared, err := s.sharesCollegiateNumber(ctx, p)
	if err != nil || shared {
		return err
	}
	if err := s.Directory.DeletePhysician(ctx, p.CollegiateNumber); err != nil {
		return &DirectoryError{Err: err}
	}
	return nil
}

// failureReason describes a failure without personal data: a directory error
// can carry the registration number in its URL or its body.
func failureReason(err error) string {
	var de *DirectoryError
	if !errors.As(err, &de) {
		return err.Error()
	}
	var api *directory.APIError
	switch {
	case errors.As(err, &api):
		return fmt.Sprintf("directory: HTTP %d", api.Status)
	case errors.Is(err, context.DeadlineExceeded):
		return "directory: timeout"
	default:
		return "directory: unavailable"
	}
}
