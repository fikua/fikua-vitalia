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

// seed gives a practitioner an enrolment, a webhook event, an adapter call
// and a login event.
func seed(t *testing.T, st *store.Store, coll, enrollmentID string) store.Practitioner {
	t.Helper()
	ctx := context.Background()
	p, err := st.FindOrCreatePractitioner(ctx, store.Practitioner{FullName: "Laia Puig", AdministrativeNumber: "A1", CollegiateNumber: coll})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	e := cgcom.Enrollment{ID: enrollmentID, State: cgcom.Initiated, CollegiateNumber: coll, UpdatedAt: &now}
	if _, err := st.UpsertEnrollment(ctx, p.ID, e, []byte(`{}`), true); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RecordWebhook(ctx, store.WebhookEvent{EventID: "ev-" + enrollmentID, ReceivedAt: now, SignatureValid: true,
		EnrollmentID: enrollmentID, RawBody: `{}`, Status: store.WebhookApplied}); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordCall(ctx, cgcom.Call{At: now, Operation: "createEnrollment", Method: "POST", Path: "/x", EnrollmentID: enrollmentID}); err != nil {
		t.Fatal(err)
	}
	if err := st.RecordLogin(ctx, store.LoginEvent{At: now, Outcome: store.LoginGranted, PractitionerID: p.ID, CollegiateNumber: coll}); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestDeletePractitioner_RemovesEverythingOfOneAndKeepsTheRest(t *testing.T) {
	st := storetest.Open(t)
	ctx := context.Background()
	const gone, kept = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa", "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	p := seed(t, st, "282812341", gone)
	other := seed(t, st, "282812342", kept)

	if err := st.DeletePractitioner(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Practitioner(ctx, p.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("practitioner: %v", err)
	}
	if _, err := st.Enrollment(ctx, gone); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("enrollment: %v", err)
	}
	if h, _ := st.WebhooksOf(ctx, gone); len(h) != 0 {
		t.Fatalf("%d webhook events left", len(h))
	}
	if c, _ := st.CallsOf(ctx, gone); len(c) != 0 {
		t.Fatalf("%d calls left", len(c))
	}
	if l, _ := st.LoginsOf(ctx, p.ID); len(l) != 0 {
		t.Fatalf("%d logins left", len(l))
	}
	if d, err := st.EnrollmentDeleted(ctx, gone); err != nil || !d {
		t.Fatalf("tombstone = %v, %v", d, err)
	}

	// The other practitioner keeps all of theirs, and has no tombstone.
	if _, err := st.Enrollment(ctx, kept); err != nil {
		t.Fatalf("other enrollment: %v", err)
	}
	if h, _ := st.WebhooksOf(ctx, kept); len(h) != 1 {
		t.Fatalf("other webhook events = %d", len(h))
	}
	if c, _ := st.CallsOf(ctx, kept); len(c) != 1 {
		t.Fatalf("other calls = %d", len(c))
	}
	if l, _ := st.LoginsOf(ctx, other.ID); len(l) != 1 {
		t.Fatalf("other logins = %d", len(l))
	}
	if d, _ := st.EnrollmentDeleted(ctx, kept); d {
		t.Fatal("a live enrolment has no tombstone")
	}

	// A second delete finds nothing.
	if err := st.DeletePractitioner(ctx, p.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("second delete: %v", err)
	}
}

func TestDeletePractitioner_ThenTheSamePairCanBeRegisteredAgain(t *testing.T) {
	st := storetest.Open(t)
	ctx := context.Background()
	const id = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	p := seed(t, st, "282812341", id)
	if err := st.DeletePractitioner(ctx, p.ID); err != nil {
		t.Fatal(err)
	}
	again, err := st.FindOrCreatePractitioner(ctx, store.Practitioner{FullName: "Laia Puig", AdministrativeNumber: "A1", CollegiateNumber: "282812341"})
	if err != nil || again.ID == p.ID {
		t.Fatalf("registered again: %+v, %v", again, err)
	}

	// The adapter hands the same enrolment back: storing it clears the tombstone.
	now := time.Now()
	if _, err := st.UpsertEnrollment(ctx, again.ID, cgcom.Enrollment{ID: id, State: cgcom.Completed, UpdatedAt: &now}, []byte(`{}`), true); err != nil {
		t.Fatal(err)
	}
	if d, _ := st.EnrollmentDeleted(ctx, id); d {
		t.Fatal("tombstone not cleared")
	}
}
