package enrollment_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/fikua/fikua-vitalia/internal/adapterstub"
	"github.com/fikua/fikua-vitalia/internal/cgcom"
	"github.com/fikua/fikua-vitalia/internal/enrollment"
	"github.com/fikua/fikua-vitalia/internal/store"
	"github.com/fikua/fikua-vitalia/internal/store/storetest"
	"github.com/fikua/fikua-vitalia/internal/webhook"
)

// calls records the "METHOD path" of every request the adapter receives.
type calls struct {
	mu  sync.Mutex
	got []string
}

func (c *calls) add(r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.got = append(c.got, r.Method+" "+r.URL.Path)
}

func (c *calls) count(suffix string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, g := range c.got {
		if strings.HasSuffix(g, suffix) {
			n++
		}
	}
	return n
}

// newDeleteEnv is newEnv with a hook in front of the adapter: intercept may
// answer a request itself (and return true) or let the stub handle it.
func newDeleteEnv(t *testing.T, intercept func(w http.ResponseWriter, r *http.Request) bool) (*env, *calls) {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	st := storetest.Open(t)
	stub := &adapterstub.Stub{Token: "tok", PortalURL: "https://portal.test/", WebhookSecret: secret}
	rec := &calls{}
	inner := stub.Handler()
	adapterSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.add(r)
		if intercept != nil && intercept(w, r) {
			return
		}
		inner.ServeHTTP(w, r)
	}))
	t.Cleanup(adapterSrv.Close)
	u, _ := url.Parse(adapterSrv.URL)
	client := cgcom.NewClient(u, &http.Client{Timeout: 5 * time.Second}, cgcom.StaticTokenSource("tok"), st)
	svc := enrollment.New(st, client, logger, false)
	receiver := &webhook.Receiver{Secret: secret, Tolerance: 5 * time.Minute, Sink: st, Logger: logger}
	platformSrv := httptest.NewServer(receiver)
	t.Cleanup(platformSrv.Close)
	stub.WebhookURL = platformSrv.URL
	return &env{stub: stub, st: st, svc: svc}, rec
}

func problem(w http.ResponseWriter, status int, typ string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `{"type":%q,"title":"x","status":%d}`, typ, status)
}

// complete confirms the DoctorID of a physician whose registration number
// ends in 0: the enrolment is COMPLETED.
func (e *env) complete(t *testing.T) (store.Practitioner, store.Enrollment) {
	t.Helper()
	p, enr := e.enrol(t, "282812340")
	if err := e.svc.Decide(context.Background(), enr.ID, cgcom.Confirm); err != nil {
		t.Fatal(err)
	}
	if got := e.state(t, enr.ID); got.State != cgcom.Completed {
		t.Fatalf("state = %s, want COMPLETED", got.State)
	}
	return p, enr
}

func (e *env) stubState(t *testing.T, id string) cgcom.State {
	t.Helper()
	for _, en := range e.stub.Snapshot() {
		if en.ID == id {
			return en.State
		}
	}
	t.Fatalf("stub has no enrollment %s", id)
	return ""
}

func (e *env) assertGone(t *testing.T, p store.Practitioner, enrollmentID string) {
	t.Helper()
	ctx := context.Background()
	if _, err := e.st.Practitioner(ctx, p.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("practitioner still there: %v", err)
	}
	if list, _ := e.st.EnrollmentsOf(ctx, p.ID); len(list) != 0 {
		t.Fatalf("%d enrollments left", len(list))
	}
	if c, _ := e.st.CallsOf(ctx, enrollmentID); len(c) != 0 {
		t.Fatalf("%d adapter calls left", len(c))
	}
	if gone, err := e.st.EnrollmentDeleted(ctx, enrollmentID); err != nil || !gone {
		t.Fatalf("tombstone = %v, %v", gone, err)
	}
}

func TestDeleteCancelsAnOpenEnrolment(t *testing.T) {
	e, rec := newDeleteEnv(t, nil)
	dir := &fakeDirectory{}
	e.svc.Directory = dir
	p, enr := e.enrol(t, "282812345")

	res, err := e.svc.DeletePractitioner(context.Background(), p, false)
	if err != nil || res.Outcome != enrollment.DeletedCancelled || res.DirectoryErr != nil {
		t.Fatalf("result = %+v, %v", res, err)
	}
	if got := e.stubState(t, enr.ID); got != cgcom.Cancelled {
		t.Fatalf("adapter state = %s", got)
	}
	if rec.count("/withdrawal") != 0 || rec.count("/cancellation") != 1 {
		t.Fatalf("adapter calls = %v", rec.got)
	}
	if len(dir.deleted) != 1 || dir.deleted[0] != "282812345" {
		t.Fatalf("directory deletes = %v", dir.deleted)
	}
	e.assertGone(t, p, enr.ID)
}

func TestDeleteWithdrawsACompletedEnrolment(t *testing.T) {
	e, rec := newDeleteEnv(t, nil)
	p, enr := e.complete(t)

	res, err := e.svc.DeletePractitioner(context.Background(), p, false)
	if err != nil || res.Outcome != enrollment.DeletedWithdrawn {
		t.Fatalf("result = %+v, %v", res, err)
	}
	if got := e.stubState(t, enr.ID); got != cgcom.Withdrawn {
		t.Fatalf("adapter state = %s", got)
	}
	if rec.count("/withdrawal") != 1 {
		t.Fatalf("adapter calls = %v", rec.got)
	}
	e.assertGone(t, p, enr.ID)
}

func TestDeleteReadsTheAdapterFirst(t *testing.T) {
	// Our copy says INITIATED, but the adapter already completed it: the
	// delete must withdraw, not cancel.
	e, rec := newDeleteEnv(t, nil)
	p, enr := e.enrol(t, "282812340") // PENDING_CONFIRMATION at the adapter
	// Confirm straight at the adapter, behind our back.
	adapterCall(t, e, "/api/v1/enrollments/"+enr.ID+"/confirmation", `{"decision":"confirm"}`)
	if got := e.state(t, enr.ID); got.State != cgcom.PendingConfirmation {
		t.Fatalf("our copy = %s", got.State)
	}
	res, err := e.svc.DeletePractitioner(context.Background(), p, false)
	if err != nil || res.Outcome != enrollment.DeletedWithdrawn {
		t.Fatalf("result = %+v, %v", res, err)
	}
	if rec.count("/cancellation") != 0 {
		t.Fatalf("cancelled a completed enrolment: %v", rec.got)
	}
}

func adapterCall(t *testing.T, e *env, path, body string) {
	t.Helper()
	srv := httptest.NewServer(e.stub.Handler())
	defer srv.Close()
	req, _ := http.NewRequest(http.MethodPost, srv.URL+path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer tok")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("adapter call %s: %v %v", path, resp, err)
	}
	resp.Body.Close()
}

func TestDeleteLeavesFinalEnrolmentsAlone(t *testing.T) {
	e, rec := newDeleteEnv(t, nil)
	p, enr := e.enrol(t, "282812345")
	e.act(t, enr.ID, "reject-registry")

	res, err := e.svc.DeletePractitioner(context.Background(), p, false)
	if err != nil || res.Outcome != enrollment.DeletedNothing {
		t.Fatalf("result = %+v, %v", res, err)
	}
	if rec.count("/cancellation") != 0 || rec.count("/withdrawal") != 0 {
		t.Fatalf("adapter calls = %v", rec.got)
	}
	e.assertGone(t, p, enr.ID)
}

func TestDeleteSkipsAnEnrolmentTheAdapterNoLongerKnows(t *testing.T) {
	e, _ := newDeleteEnv(t, func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodGet {
			problem(w, http.StatusNotFound, "enrollment_not_found")
			return true
		}
		return false
	})
	p, enr := e.enrol(t, "282812345")
	res, err := e.svc.DeletePractitioner(context.Background(), p, false)
	if err != nil || res.Outcome != enrollment.DeletedNothing {
		t.Fatalf("result = %+v, %v", res, err)
	}
	e.assertGone(t, p, enr.ID)
}

func TestDeleteWithdrawalAnswers(t *testing.T) {
	tests := []struct {
		name        string
		status      int
		typ         string
		unsupported bool // the page that offers "only in the clinic"
		abort       bool // any other error: nothing deleted
		deleted     bool
	}{
		{name: "route missing: 404 without problem type", status: 404, typ: "", unsupported: true},
		{name: "route missing: 404 with another type", status: 404, typ: "not_found", unsupported: true},
		{name: "405", status: 405, typ: "", unsupported: true},
		{name: "501", status: 501, typ: "", unsupported: true},
		{name: "enrolment gone: 404 enrollment_not_found", status: 404, typ: "enrollment_not_found", deleted: true},
		{name: "unexpected 409", status: 409, typ: "enrollment_state_conflict", abort: true},
		{name: "503", status: 503, typ: "issuer_unavailable", abort: true},
		{name: "500", status: 500, typ: "internal_error", abort: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e, _ := newDeleteEnv(t, func(w http.ResponseWriter, r *http.Request) bool {
				if strings.HasSuffix(r.URL.Path, "/withdrawal") {
					if tt.typ == "" {
						http.Error(w, "no route", tt.status)
					} else {
						problem(w, tt.status, tt.typ)
					}
					return true
				}
				return false
			})
			dir := &fakeDirectory{}
			e.svc.Directory = dir
			p, enr := e.complete(t)

			res, err := e.svc.DeletePractitioner(context.Background(), p, false)
			var unsupported *enrollment.WithdrawalUnsupportedError
			switch {
			case tt.deleted:
				if err != nil {
					t.Fatalf("err = %v", err)
				}
				e.assertGone(t, p, enr.ID)
				return
			case tt.unsupported:
				if !errors.As(err, &unsupported) {
					t.Fatalf("err = %v, want WithdrawalUnsupportedError", err)
				}
			case tt.abort:
				var pe *cgcom.ProblemError
				if err == nil || errors.As(err, &unsupported) || !errors.As(err, &pe) || pe.Status != tt.status {
					t.Fatalf("err = %v, want the adapter's %d", err, tt.status)
				}
			}
			// Nothing was deleted, here or in the directory.
			if _, err := e.st.Practitioner(context.Background(), p.ID); err != nil {
				t.Fatalf("practitioner: %v", err)
			}
			if gone, _ := e.st.EnrollmentDeleted(context.Background(), enr.ID); gone || len(dir.deleted) != 0 || res.Outcome == enrollment.DeletedWithdrawn {
				t.Fatalf("something was deleted: tombstone=%v directory=%v outcome=%s", gone, dir.deleted, res.Outcome)
			}
		})
	}
}

func TestDeleteDoesNotCancelWhenTheAdapterCannotWithdraw(t *testing.T) {
	// The adapter keeps the COMPLETED enrolment, and the delete must not
	// fall back to a cancellation (which would answer 409).
	e, rec := newDeleteEnv(t, nil)
	e.stub.NoWithdrawal = true
	p, enr := e.complete(t)
	_, err := e.svc.DeletePractitioner(context.Background(), p, false)
	var unsupported *enrollment.WithdrawalUnsupportedError
	if !errors.As(err, &unsupported) {
		t.Fatalf("err = %v", err)
	}
	if rec.count("/cancellation") != 0 || e.stubState(t, enr.ID) != cgcom.Completed {
		t.Fatalf("adapter calls = %v", rec.got)
	}
}

func TestDeleteLocalOnlyLeavesTheAdapterAlone(t *testing.T) {
	e, rec := newDeleteEnv(t, nil)
	e.stub.NoWithdrawal = true
	dir := &fakeDirectory{}
	e.svc.Directory = dir
	p, enr := e.complete(t)
	before := len(rec.got)

	res, err := e.svc.DeletePractitioner(context.Background(), p, true)
	if err != nil || res.Outcome != enrollment.DeletedLocalOnly {
		t.Fatalf("result = %+v, %v", res, err)
	}
	if len(rec.got) != before {
		t.Fatalf("the adapter was called: %v", rec.got[before:])
	}
	if got := e.stubState(t, enr.ID); got != cgcom.Completed {
		t.Fatalf("adapter state = %s, want COMPLETED", got)
	}
	if len(dir.deleted) != 1 {
		t.Fatalf("directory deletes = %v", dir.deleted)
	}
	e.assertGone(t, p, enr.ID)

	// The adapter hands the same COMPLETED enrolment back on a new
	// registration: it is live again, so its webhooks are applied.
	p2, enr2 := e.enrol(t, "282812340")
	if enr2.ID != enr.ID || p2.ID == p.ID {
		t.Fatalf("new registration: enrollment %s (was %s), practitioner %d (was %d)", enr2.ID, enr.ID, p2.ID, p.ID)
	}
	if gone, _ := e.st.EnrollmentDeleted(context.Background(), enr.ID); gone {
		t.Fatal("the tombstone of a live enrolment must be cleared")
	}
}

func TestDeleteDirectoryFailureStillDeletes(t *testing.T) {
	e, _ := newDeleteEnv(t, nil)
	dir := &fakeDirectory{delErr: errors.New("keycloak unreachable")}
	e.svc.Directory = dir
	p, enr := e.enrol(t, "282812345")

	res, err := e.svc.DeletePractitioner(context.Background(), p, false)
	var de *enrollment.DirectoryError
	if err != nil || !errors.As(res.DirectoryErr, &de) || res.Outcome != enrollment.DeletedCancelled {
		t.Fatalf("result = %+v, %v", res, err)
	}
	e.assertGone(t, p, enr.ID)
}

func TestDeleteKeepsTheDirectoryUserOfAnotherPhysicianWithTheSameNumber(t *testing.T) {
	e, _ := newDeleteEnv(t, nil)
	dir := &fakeDirectory{}
	e.svc.Directory = dir
	p, _ := e.enrol(t, "282812345")
	if _, err := e.svc.Enrol(context.Background(), enrollment.NewPractitioner{
		FullName: "Otro", AdministrativeNumber: "X1234567L", CollegiateNumber: "282812345"}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.DeletePractitioner(context.Background(), p, false); err != nil {
		t.Fatal(err)
	}
	if len(dir.deleted) != 0 {
		t.Fatalf("deleted the directory user another physician uses: %v", dir.deleted)
	}
}

func TestLateWebhookOfADeletedEnrolmentIsIgnoredAndDoesNotAdopt(t *testing.T) {
	e, _ := newDeleteEnv(t, nil)
	e.svc.AdoptAfter = 0 // an unknown enrolment would be adopted at once
	ctx := context.Background()
	p, enr := e.enrol(t, "282812345")
	if _, err := e.svc.DeletePractitioner(ctx, p, false); err != nil {
		t.Fatal(err)
	}

	for _, en := range e.stub.Snapshot() {
		if en.ID == enr.ID {
			sent := e.stub.SendEvent(ctx, cgcom.Event{EventID: "11111111-1111-4111-8111-111111111111",
				Event: cgcom.EventStateChanged, OccurredAt: time.Now(), Enrollment: en})
			if sent.Err != nil || sent.Status != http.StatusOK {
				t.Fatalf("webhook: %+v", sent)
			}
		}
	}
	e.svc.ProcessPending(ctx)

	hooks, err := e.st.RecentWebhooks(ctx, 10)
	if err != nil || len(hooks) != 1 || hooks[0].Status != store.WebhookIgnored {
		t.Fatalf("webhooks = %+v, %v", hooks, err)
	}
	if rows, _ := e.st.ListPractitioners(ctx); len(rows) != 0 {
		t.Fatalf("the physician came back: %+v", rows)
	}
}

func TestPhysicianCanBeRegisteredAgainAfterDelete(t *testing.T) {
	e, _ := newDeleteEnv(t, nil)
	ctx := context.Background()
	p, enr := e.enrol(t, "282812345")
	if _, err := e.svc.DeletePractitioner(ctx, p, false); err != nil {
		t.Fatal(err)
	}
	p2, enr2 := e.enrol(t, "282812345")
	if p2.ID == p.ID || enr2.ID == enr.ID || enr2.State != cgcom.Initiated {
		t.Fatalf("practitioner %d (was %d), enrollment %s (was %s) %s", p2.ID, p.ID, enr2.ID, enr.ID, enr2.State)
	}
}
