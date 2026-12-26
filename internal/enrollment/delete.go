package enrollment

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/fikua/fikua-vitalia/internal/audit"
	"github.com/fikua/fikua-vitalia/internal/cgcom"
	"github.com/fikua/fikua-vitalia/internal/store"
)

// What DeletePractitioner did at the adapter.
const (
	DeletedWithdrawn = "withdrawn"  // a completed enrolment was withdrawn
	DeletedCancelled = "cancelled"  // an open enrolment was cancelled
	DeletedNothing   = "none"       // nothing to close at the adapter
	DeletedLocalOnly = "local_only" // HR chose to leave the adapter as it was
	DeletedExpired   = "expired"    // the daily clean-up; the adapter is not called
)

// WithdrawalUnsupportedError reports that the adapter cannot withdraw a
// completed enrolment yet (it predates contract 1.5.0). Nothing was deleted.
type WithdrawalUnsupportedError struct{ Err error }

func (e *WithdrawalUnsupportedError) Error() string {
	return "adapter without withdrawal: " + e.Err.Error()
}
func (e *WithdrawalUnsupportedError) Unwrap() error { return e.Err }

// DeleteResult is what DeletePractitioner did.
type DeleteResult struct {
	Outcome string
	// DirectoryErr is set when the physician was deleted but their user could
	// not be removed from the clinic's identity provider.
	DirectoryErr error
}

// DeletePractitioner removes a physician so they can be registered and
// enrolled again. Unless localOnly, it first closes every enrolment at the
// adapter, reading each one first (the source of truth): an open one is
// cancelled, a completed one withdrawn, a final one left alone, one the
// adapter no longer knows skipped. Any other adapter failure aborts with
// nothing deleted. It then deletes the physician locally in one transaction
// and, last, their user in the directory: a failure there is reported in the
// result, not as an error, because the delete itself is done.
//
// With localOnly the adapter is not called: its enrolments stay as they are.
func (s *Service) DeletePractitioner(ctx context.Context, p store.Practitioner, localOnly bool) (DeleteResult, error) {
	res := DeleteResult{Outcome: DeletedNothing}
	if localOnly {
		res.Outcome = DeletedLocalOnly
	} else {
		outcome, err := s.closeEnrollments(ctx, p.ID)
		if err != nil {
			return res, err
		}
		res.Outcome = outcome
	}

	// Another physician may share the registration number (the unique key is
	// the pair with the DNI): then the directory user is not ours to delete.
	shared, err := s.sharesCollegiateNumber(ctx, p)
	if err != nil {
		return res, err
	}
	if err := s.store.DeletePractitioner(ctx, p.ID); err != nil {
		return res, fmt.Errorf("delete practitioner: %w", err)
	}
	audit.PractitionerDeleted(ctx, p.ID, res.Outcome)

	if s.Directory != nil && !shared {
		if err := s.Directory.DeletePhysician(ctx, p.CollegiateNumber); err != nil {
			s.logger.Warn("directory delete failed", "err", err, "practitioner_id", p.ID)
			res.DirectoryErr = &DirectoryError{Err: err}
		}
	}
	return res, nil
}

func (s *Service) sharesCollegiateNumber(ctx context.Context, p store.Practitioner) (bool, error) {
	rows, err := s.store.ListPractitioners(ctx)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(rows, func(r store.PractitionerRow) bool {
		return r.ID != p.ID && r.CollegiateNumber == p.CollegiateNumber
	}), nil
}

// closeEnrollments refreshes every enrolment of the practitioner from the
// adapter and closes the open and the completed ones.
func (s *Service) closeEnrollments(ctx context.Context, practitionerID int64) (string, error) {
	stored, err := s.store.EnrollmentsOf(ctx, practitionerID)
	if err != nil {
		return "", err
	}
	var current []cgcom.Enrollment
	for _, e := range stored {
		r, err := s.client.GetEnrollment(ctx, e.ID)
		if isProblem(err, http.StatusNotFound) {
			continue // already gone at the adapter
		}
		if err != nil {
			return "", err
		}
		if _, err := s.store.UpsertEnrollment(ctx, 0, r.Enrollment, r.Raw, true); err != nil {
			return "", fmt.Errorf("store enrollment: %w", err)
		}
		current = append(current, r.Enrollment)
	}
	// Completed ones first: if the adapter cannot withdraw, nothing was
	// cancelled yet.
	slices.SortStableFunc(current, func(a, b cgcom.Enrollment) int {
		return b2i(b.State.CanWithdraw()) - b2i(a.State.CanWithdraw())
	})

	outcome := DeletedNothing
	for _, e := range current {
		var r cgcom.Result
		var err error
		var did string
		switch {
		case e.State.CanWithdraw():
			r, err = s.client.Withdraw(ctx, e.ID)
			if withdrawalUnsupported(err) {
				return "", &WithdrawalUnsupportedError{Err: err}
			}
			did = DeletedWithdrawn
		case e.State.CanCancel():
			r, err = s.client.Cancel(ctx, e.ID)
			did = DeletedCancelled
		default:
			continue // final: nothing to close
		}
		if isProblem(err, http.StatusNotFound) {
			continue // gone between the read and the call
		}
		if err != nil {
			return "", err
		}
		if _, err := s.store.UpsertEnrollment(ctx, 0, r.Enrollment, r.Raw, true); err != nil {
			return "", fmt.Errorf("store enrollment: %w", err)
		}
		if did == DeletedWithdrawn || outcome == DeletedNothing {
			outcome = did
		}
	}
	return outcome, nil
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func isProblem(err error, status int) bool {
	var pe *cgcom.ProblemError
	return errors.As(err, &pe) && pe.Status == status
}

// withdrawalUnsupported tells an adapter without the withdrawal route from
// an adapter that knows the enrolment is not there: the contract's 404 has
// the enrollment_not_found type, a missing route has none. 405 and 501 say
// the same.
func withdrawalUnsupported(err error) bool {
	var pe *cgcom.ProblemError
	if !errors.As(err, &pe) {
		return false
	}
	switch pe.Status {
	case http.StatusNotFound:
		return pe.Problem.Type != "enrollment_not_found"
	case http.StatusMethodNotAllowed, http.StatusNotImplemented:
		return true
	}
	return false
}
