package store_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/fikua/fikua-vitalia/internal/cgcom"
	"github.com/fikua/fikua-vitalia/internal/store"
	"github.com/fikua/fikua-vitalia/internal/store/storetest"
)

const day = 24 * time.Hour

func physician(t *testing.T, st *store.Store, coll string) store.Practitioner {
	t.Helper()
	p, err := st.FindOrCreatePractitioner(context.Background(), store.Practitioner{
		FullName: "Laia Puig", AdministrativeNumber: "A" + coll, CollegiateNumber: coll})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func login(t *testing.T, st *store.Store, id int64, outcome string, at time.Time) {
	t.Helper()
	if err := st.RecordLogin(context.Background(), store.LoginEvent{At: at, Outcome: outcome, PractitionerID: id}); err != nil {
		t.Fatal(err)
	}
}

// Timestamps are text with a variable number of decimals: "...00Z" sorts after
// "...00.5Z" as text, but it is earlier.
func TestDeleteExpiredLogs_ComparesInstantsNotText(t *testing.T) {
	st := storetest.Open(t)
	ctx := context.Background()
	cutoff := time.Date(2026, 1, 1, 12, 0, 0, 500_000_000, time.UTC)
	before, exact := cutoff.Truncate(time.Second), cutoff
	for _, at := range []time.Time{before, exact} {
		if err := st.RecordCall(ctx, cgcom.Call{At: at, Operation: "op", Method: "GET", Path: "/"}); err != nil {
			t.Fatal(err)
		}
		if _, err := st.RecordWebhook(ctx, store.WebhookEvent{ReceivedAt: at, Status: store.WebhookRejected}); err != nil {
			t.Fatal(err)
		}
		login(t, st, 0, store.LoginDenied, at)
	}
	got, err := st.DeleteExpiredLogs(ctx, store.Cutoffs{Technical: cutoff, Activity: cutoff.Add(-60 * day)})
	if err != nil || got != (store.Expired{WebhookEvents: 1, AdapterCalls: 1, LoginEvents: 1}) {
		t.Fatalf("deleted = %+v, %v; want one row of each", got, err)
	}
	calls, _ := st.RecentCalls(ctx, 10)
	if len(calls) != 1 || !calls[0].At.Equal(exact) {
		t.Fatalf("calls left = %+v; want the one exactly at the cutoff", calls)
	}
}

func TestInactivePractitioners_WhatCountsAsActivity(t *testing.T) {
	now := time.Now()
	at := func(days int) *time.Time { v := now.Add(time.Duration(days) * day); return &v }
	// Everything is registered today; the cutoff is 10 days from now.
	since := now.Add(10 * day)
	tests := []struct {
		name     string
		prepare  func(t *testing.T, st *store.Store, id int64)
		inactive bool
	}{
		{"only registered", func(*testing.T, *store.Store, int64) {}, true},
		{"granted login after the cutoff", func(t *testing.T, st *store.Store, id int64) {
			login(t, st, id, store.LoginGranted, *at(11))
		}, false},
		{"denied login after the cutoff", func(t *testing.T, st *store.Store, id int64) {
			login(t, st, id, store.LoginDenied, *at(11))
		}, true},
		{"enrolment changed after the cutoff", func(t *testing.T, st *store.Store, id int64) {
			upsert(t, st, id, cgcom.Enrollment{ID: "e1", State: cgcom.Initiated, UpdatedAt: at(11)})
		}, false},
		{"enrolment changed before the cutoff", func(t *testing.T, st *store.Store, id int64) {
			upsert(t, st, id, cgcom.Enrollment{ID: "e1", State: cgcom.Initiated, UpdatedAt: at(9)})
		}, true},
		{"enrolment without a date from the adapter", func(t *testing.T, st *store.Store, id int64) {
			upsert(t, st, id, cgcom.Enrollment{ID: "e1", State: cgcom.Initiated})
		}, true},
		{"enrolment stored after the cutoff with an older date from the adapter", func(t *testing.T, st *store.Store, id int64) {
			upsert(t, st, id, cgcom.Enrollment{ID: "e1", State: cgcom.Initiated, UpdatedAt: at(-200)})
			backdate(t, st, `UPDATE practitioners SET created_at = $1`, now.Add(-200*day))
			backdate(t, st, `UPDATE enrollments SET created_at = $1`, now.Add(11*day))
		}, false},
		{"refresh after the cutoff that changes nothing", func(t *testing.T, st *store.Store, id int64) {
			upsert(t, st, id, cgcom.Enrollment{ID: "e1", State: cgcom.Initiated, UpdatedAt: at(-1)})
			backdate(t, st, `UPDATE enrollments SET synced_at = $1`, now.Add(11*day))
		}, true},
		{"enrolment without a date from the adapter, received after the cutoff", func(t *testing.T, st *store.Store, id int64) {
			upsert(t, st, id, cgcom.Enrollment{ID: "e1", State: cgcom.Initiated})
			backdate(t, st, `UPDATE enrollments SET synced_at = $1`, now.Add(11*day))
		}, false},
		{"DoctorID invalidated after the cutoff", func(t *testing.T, st *store.Store, id int64) {
			upsert(t, st, id, cgcom.Enrollment{ID: "e1", State: cgcom.Completed})
			if err := st.MarkInvalidated(context.Background(), "e1", "revoked", "p", *at(11)); err != nil {
				t.Fatal(err)
			}
		}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st := storetest.Open(t)
			ctx := context.Background()
			p := physician(t, st, "282812341")
			tt.prepare(t, st, p.ID)
			ids, err := st.InactivePractitioners(ctx, since)
			if err != nil || (len(ids) == 1) != tt.inactive {
				t.Fatalf("inactive = %v, %v; want %v", ids, err, tt.inactive)
			}
			// The delete checks the same rule again.
			deleted, err := st.DeleteInactivePractitioner(ctx, p.ID, since, func(context.Context, store.Practitioner) error { return nil })
			if err != nil || deleted != tt.inactive {
				t.Fatalf("deleted = %v, %v; want %v", deleted, err, tt.inactive)
			}
		})
	}
}

// backdate runs an update with one date, for the dates the store sets itself.
func backdate(t *testing.T, st *store.Store, query string, at time.Time) {
	t.Helper()
	if err := st.ExecForTest(query, at.UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
}

func upsert(t *testing.T, st *store.Store, id int64, e cgcom.Enrollment) {
	t.Helper()
	if _, err := st.UpsertEnrollment(context.Background(), id, e, []byte(`{}`), true); err != nil {
		t.Fatal(err)
	}
}

func TestDeleteInactivePractitioner_FailureBeforeCommitDeletesNothing(t *testing.T) {
	st := storetest.Open(t)
	ctx := context.Background()
	p := physician(t, st, "282812341")
	upsert(t, st, p.ID, cgcom.Enrollment{ID: "e1", State: cgcom.Initiated})
	boom := errors.New("boom")
	deleted, err := st.DeleteInactivePractitioner(ctx, p.ID, time.Now().Add(day), func(_ context.Context, got store.Practitioner) error {
		if got.CollegiateNumber != p.CollegiateNumber {
			t.Errorf("callback got %+v", got)
		}
		return boom
	})
	if deleted || !errors.Is(err, boom) {
		t.Fatalf("deleted = %v, %v", deleted, err)
	}
	if _, err := st.Practitioner(ctx, p.ID); err != nil {
		t.Fatalf("practitioner: %v", err)
	}
	if gone, _ := st.EnrollmentDeleted(ctx, "e1"); gone {
		t.Fatal("tombstone left behind")
	}
}

// The count must match what a clean-up really deletes: a person decides on it.
func TestCountExpired_MatchesTheCleanUpAndDeletesNothing(t *testing.T) {
	st := storetest.Open(t)
	ctx := context.Background()
	now := time.Now().Add(100 * day)
	c := store.Cutoffs{Technical: now.Add(-30 * day), Activity: now.Add(-90 * day)}
	old := physician(t, st, "282812341")
	active := physician(t, st, "282812342")
	upsert(t, st, old.ID, cgcom.Enrollment{ID: "e1", State: cgcom.Initiated})
	login(t, st, active.ID, store.LoginGranted, now.Add(-10*day))
	login(t, st, active.ID, store.LoginGranted, now.Add(-91*day)) // expired
	login(t, st, 0, store.LoginDenied, now.Add(-31*day))          // expired
	login(t, st, old.ID, store.LoginDenied, now.Add(-1*day))      // recent, goes with the physician
	for _, id := range []string{"e1", "other"} {                  // recent: only e1 goes with the physician
		if err := st.RecordCall(ctx, cgcom.Call{At: now.Add(-1 * day), Operation: "op", Method: "GET", Path: "/", EnrollmentID: id}); err != nil {
			t.Fatal(err)
		}
		if _, err := st.RecordWebhook(ctx, store.WebhookEvent{EventID: id, ReceivedAt: now.Add(-1 * day), EnrollmentID: id, Status: store.WebhookApplied}); err != nil {
			t.Fatal(err)
		}
	}
	want := store.Expired{WebhookEvents: 1, AdapterCalls: 1, LoginEvents: 3, Enrollments: 1, Practitioners: 1}
	for range 2 { // counting twice gives the same: it deletes nothing
		if got, err := st.CountExpired(ctx, c); err != nil || got != want {
			t.Fatalf("count = %+v, %v; want %+v", got, err, want)
		}
	}

	if _, err := st.DeleteExpiredLogs(ctx, c); err != nil {
		t.Fatal(err)
	}
	if ok, err := st.DeleteInactivePractitioner(ctx, old.ID, c.Activity, func(context.Context, store.Practitioner) error { return nil }); err != nil || !ok {
		t.Fatalf("delete = %v, %v", ok, err)
	}
	logins, _ := st.RecentLogins(ctx, 10)
	calls, _ := st.RecentCalls(ctx, 10)
	hooks, _ := st.RecentWebhooks(ctx, 10)
	if len(logins) != 1 || len(calls) != 1 || len(hooks) != 1 {
		t.Fatalf("left: %d logins, %d calls, %d webhooks; want 1 of each", len(logins), len(calls), len(hooks))
	}
	if got, err := st.CountExpired(ctx, c); err != nil || got != (store.Expired{}) {
		t.Fatalf("count after the clean-up = %+v, %v", got, err)
	}
}
