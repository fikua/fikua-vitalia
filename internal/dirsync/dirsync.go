// Package dirsync is the one-off move of the clinic's physicians to another
// directory (`vitalia directory-sync`). The clinic's own database is the
// source of truth: every practitioner HR registered is created or updated in
// the directory, and the stored DoctorID bindings can be cleared, as they
// name the issuer of the old directory.
package dirsync

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/fikua/fikua-vitalia/internal/directory"
	"github.com/fikua/fikua-vitalia/internal/store"
)

// Source is the part of the store the sync reads and changes.
type Source interface {
	ListPractitioners(ctx context.Context) ([]store.PractitionerRow, error)
	ResetAllDoctorIDBindings(ctx context.Context) (int64, error)
}

// Directory is the directory that receives the physicians.
type Directory interface {
	EnsurePhysician(ctx context.Context, p directory.Physician) error
}

// Options of one run.
type Options struct {
	ResetBindings bool // clear every DoctorID binding after the sync
	DryRun        bool // only report, change nothing
}

// Result counts what a run did (or, in a dry run, would do).
type Result struct {
	Total         int
	Synced        int
	Failed        int
	BindingsReset int
}

// ErrFailures is returned when at least one physician could not be synced.
var ErrFailures = errors.New("some physicians could not be synced")

// Run syncs every practitioner. A failure on one physician does not stop the
// others; the error then wraps ErrFailures. The log has one line per
// physician (internal id and outcome, never names or administrative numbers)
// and a summary. Running it twice changes nothing the second time.
func Run(ctx context.Context, src Source, dir Directory, opts Options, logger *slog.Logger) (Result, error) {
	var res Result
	rows, err := src.ListPractitioners(ctx)
	if err != nil {
		return res, err
	}
	res.Total = len(rows)
	for _, r := range rows {
		if err := ctx.Err(); err != nil {
			return res, err
		}
		if opts.DryRun {
			logger.Info("would sync physician", "practitioner_id", r.ID, "registration_number", r.CollegiateNumber)
			res.Synced++
			continue
		}
		err := dir.EnsurePhysician(ctx, directory.Physician{CollegiateNumber: r.CollegiateNumber,
			AdministrativeNumber: r.AdministrativeNumber, FullName: r.FullName, Email: r.Email, Specialty: r.Specialty})
		if err != nil {
			res.Failed++
			logger.Error("physician sync failed", "practitioner_id", r.ID, "registration_number", r.CollegiateNumber, "err", err)
			continue
		}
		res.Synced++
		logger.Info("physician synced", "practitioner_id", r.ID, "registration_number", r.CollegiateNumber)
	}
	if opts.ResetBindings {
		if opts.DryRun {
			for _, r := range rows {
				if r.DoctorIDIssuer != "" || r.DoctorIDSubject != "" {
					res.BindingsReset++
				}
			}
		} else {
			n, err := src.ResetAllDoctorIDBindings(ctx)
			if err != nil {
				return res, fmt.Errorf("reset DoctorID bindings: %w", err)
			}
			res.BindingsReset = int(n)
		}
	}
	logger.Info("directory sync finished", "dry_run", opts.DryRun, "total", res.Total, "synced", res.Synced,
		"failed", res.Failed, "bindings_reset", res.BindingsReset)
	if res.Failed > 0 {
		return res, fmt.Errorf("%w: %d of %d", ErrFailures, res.Failed, res.Total)
	}
	return res, nil
}
